package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	dbxpluginsdk "github.com/t8y2/dbx/plugins/sdk/go/dbx-plugin-sdk"
)

// The workbench moves file bodies in chunks: the host streams a picked local
// file into the sandbox, the sandbox forwards each chunk to the sidecar, and
// the sidecar feeds a pipe that the Qiniu upload consumes. Downloads run the
// other way round. Sessions are short-lived, bounded and reaped when idle so
// a closed tab never leaves a goroutine or a socket behind.

const (
	// maxTransferChunkBytes bounds one decoded chunk in either direction;
	// the JSON frame limit of the plugin protocol is 8 MiB.
	maxTransferChunkBytes = 4 << 20
	// suggestedUploadChunk is the chunk size the UI asks the host for.
	suggestedUploadChunk = 1 << 20
	// defaultDownloadChunk is the chunk size served when the UI does not
	// name one; the UI normally passes the host's preferred write size.
	defaultDownloadChunk = 512 << 10
	// maxConcurrentUploads bounds open upload sessions per sidecar.
	maxConcurrentUploads = 4
	// maxConcurrentDownloads bounds open download sessions per sidecar.
	maxConcurrentDownloads = 4
	uploadIdleTimeout      = 2 * time.Minute
	downloadIdleTimeout    = 5 * time.Minute
	// transferFinishTimeout bounds the wait for the final server response
	// after the last chunk of an upload has been handed over.
	transferFinishTimeout = 55 * time.Second
	janitorInterval       = 30 * time.Second
)

var (
	errTransferNotFound = errors.New("transfer is not open")
	errTransferClosed   = errors.New("transfer is already closed")
	errTransferTooMuch  = errors.New("received more data than the declared size")
)

type uploadSession struct {
	id         string
	client     *qiniuClient
	bucket     string
	key        string
	size       int64
	reader     *io.PipeReader
	writer     *io.PipeWriter
	cancel     context.CancelFunc
	done       chan struct{}
	mu         sync.Mutex
	received   int64
	lastActive time.Time
	closed     bool
	result     uploadResult
	err        error
}

type downloadSession struct {
	id         string
	client     *qiniuClient
	body       io.ReadCloser
	cancel     context.CancelFunc
	mu         sync.Mutex
	size       int64
	sent       int64
	lastActive time.Time
	closed     bool
}

func newTransferID() string {
	raw := make([]byte, 12)
	if _, err := rand.Read(raw); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return "t" + hex.EncodeToString(raw)
}

func (p *plugin) initTransfers() {
	if p.uploads == nil {
		p.uploads = map[string]*uploadSession{}
	}
	if p.downloads == nil {
		p.downloads = map[string]*downloadSession{}
	}
}

// startTransferJanitor reaps sessions that stopped making progress, which
// is what happens when a workbench is closed mid-transfer.
func (p *plugin) startTransferJanitor() {
	p.initTransfers()
	p.janitor.Do(func() {
		go func() {
			ticker := time.NewTicker(janitorInterval)
			defer ticker.Stop()
			for range ticker.C {
				p.reapIdleTransfers(time.Now())
			}
		}()
	})
}

func (p *plugin) reapIdleTransfers(now time.Time) {
	p.transfersMu.Lock()
	var staleUploads []*uploadSession
	for id, session := range p.uploads {
		session.mu.Lock()
		idle := now.Sub(session.lastActive) > uploadIdleTimeout
		session.mu.Unlock()
		if idle {
			staleUploads = append(staleUploads, session)
			delete(p.uploads, id)
		}
	}
	var staleDownloads []*downloadSession
	for id, session := range p.downloads {
		session.mu.Lock()
		idle := now.Sub(session.lastActive) > downloadIdleTimeout
		session.mu.Unlock()
		if idle {
			staleDownloads = append(staleDownloads, session)
			delete(p.downloads, id)
		}
	}
	p.transfersMu.Unlock()
	for _, session := range staleUploads {
		session.abort()
	}
	for _, session := range staleDownloads {
		session.close()
	}
}

// abortClientTransfers tears down every session that belongs to a
// connection that is going away.
func (p *plugin) abortClientTransfers(client *qiniuClient) {
	p.transfersMu.Lock()
	var uploads []*uploadSession
	for id, session := range p.uploads {
		if session.client == client {
			uploads = append(uploads, session)
			delete(p.uploads, id)
		}
	}
	var downloads []*downloadSession
	for id, session := range p.downloads {
		if session.client == client {
			downloads = append(downloads, session)
			delete(p.downloads, id)
		}
	}
	p.transfersMu.Unlock()
	for _, session := range uploads {
		session.abort()
	}
	for _, session := range downloads {
		session.close()
	}
}

func (s *uploadSession) abort() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	if s.cancel != nil {
		s.cancel()
	}
	// Closing the pipe unblocks a writer stuck on it and fails the upload
	// body if the server is still reading.
	_ = s.reader.CloseWithError(context.Canceled)
	_ = s.writer.CloseWithError(context.Canceled)
}

func (s *downloadSession) close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	if s.cancel != nil {
		s.cancel()
	}
	if s.body != nil {
		_ = s.body.Close()
	}
}

func (p *plugin) uploadSession(id string) *uploadSession {
	p.transfersMu.Lock()
	defer p.transfersMu.Unlock()
	return p.uploads[id]
}

func (p *plugin) downloadSession(id string) *downloadSession {
	p.transfersMu.Lock()
	defer p.transfersMu.Unlock()
	return p.downloads[id]
}

func (p *plugin) removeUpload(session *uploadSession) {
	p.transfersMu.Lock()
	if p.uploads[session.id] == session {
		delete(p.uploads, session.id)
	}
	p.transfersMu.Unlock()
}

func (p *plugin) removeDownload(session *downloadSession) {
	p.transfersMu.Lock()
	if p.downloads[session.id] == session {
		delete(p.downloads, session.id)
	}
	p.transfersMu.Unlock()
}

// transferClient resolves the open connection for a transfer method. The
// workbench always names it; a single open connection is accepted too.
func (p *plugin) transferClient(values map[string]any) (*qiniuClient, *dbxpluginsdk.PluginError) {
	return p.connectionForRequest(values)
}

// ---- upload ----

func (p *plugin) uploadOpen(values map[string]any) (any, *dbxpluginsdk.PluginError) {
	client, pluginError := p.transferClient(values)
	if pluginError != nil {
		return nil, pluginError
	}
	bucket, err := argBucket(client, values)
	if err != nil {
		return nil, invalidParams(err.Error())
	}
	key, err := argKey(values, "key", "key")
	if err != nil {
		return nil, invalidParams(err.Error())
	}
	size, ok := int64Value(values["size"])
	if !ok || size < 0 {
		return nil, invalidParams("size must be a non-negative integer")
	}
	if size > maxFileUploadBytes {
		return nil, invalidParams(fmt.Sprintf("uploads are limited to %d MiB", maxFileUploadBytes>>20))
	}
	mimeType := strings.TrimSpace(stringValue(values["contentType"]))
	if len(mimeType) > 256 || hasControlCharacters(mimeType) || strings.ContainsAny(mimeType, "\r\n\t") {
		return nil, invalidParams("contentType is invalid")
	}
	if mimeType == "" {
		mimeType = mimeTypeForPath(key)
	}
	overwrite := boolValue(values["overwrite"])
	if err := client.requireWritable(); err != nil {
		return nil, remoteError(err.Error())
	}
	p.initTransfers()
	p.transfersMu.Lock()
	if len(p.uploads) >= maxConcurrentUploads {
		p.transfersMu.Unlock()
		return nil, remoteError(fmt.Sprintf("at most %d uploads can run at once", maxConcurrentUploads))
	}
	reader, writer := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	session := &uploadSession{
		id:         newTransferID(),
		client:     client,
		bucket:     bucket,
		key:        key,
		size:       size,
		reader:     reader,
		writer:     writer,
		cancel:     cancel,
		done:       make(chan struct{}),
		lastActive: time.Now(),
	}
	p.uploads[session.id] = session
	p.transfersMu.Unlock()
	p.startTransferJanitor()

	go func() {
		defer close(session.done)
		result, err := client.uploadReader(ctx, bucket, key, reader, size, mimeType, overwrite)
		session.mu.Lock()
		session.result, session.err = result, err
		session.mu.Unlock()
		// Unblock any writer that is still parked on the pipe.
		_ = reader.Close()
	}()
	return map[string]any{"uploadId": session.id, "chunkBytes": suggestedUploadChunk}, nil
}

func (p *plugin) uploadWrite(values map[string]any) (any, *dbxpluginsdk.PluginError) {
	session := p.uploadSession(strings.TrimSpace(stringValue(values["uploadId"])))
	if session == nil {
		return nil, remoteError(errTransferNotFound.Error())
	}
	data, err := base64.StdEncoding.DecodeString(stringValue(values["dataBase64"]))
	if err != nil {
		return nil, invalidParams("dataBase64 is not valid base64")
	}
	if len(data) > maxTransferChunkBytes {
		return nil, invalidParams(fmt.Sprintf("chunks are limited to %d MiB", maxTransferChunkBytes>>20))
	}
	session.mu.Lock()
	closed := session.closed
	overflow := session.received+int64(len(data)) > session.size
	session.mu.Unlock()
	if closed {
		return nil, remoteError(errTransferClosed.Error())
	}
	if overflow {
		p.removeUpload(session)
		session.abort()
		return nil, remoteError(errTransferTooMuch.Error())
	}
	written, err := session.writer.Write(data)
	if err != nil {
		// The pipe broke because the upload failed or was aborted; report
		// the underlying cause rather than the pipe error.
		p.removeUpload(session)
		session.abort()
		session.mu.Lock()
		cause := session.err
		session.mu.Unlock()
		if cause != nil {
			return nil, remoteError(cause.Error())
		}
		return nil, remoteError("upload was cancelled")
	}
	session.mu.Lock()
	session.received += int64(written)
	received := session.received
	session.lastActive = time.Now()
	session.mu.Unlock()
	return map[string]any{"received": received}, nil
}

func (p *plugin) uploadFinish(values map[string]any) (any, *dbxpluginsdk.PluginError) {
	session := p.uploadSession(strings.TrimSpace(stringValue(values["uploadId"])))
	if session == nil {
		return nil, remoteError(errTransferNotFound.Error())
	}
	session.mu.Lock()
	if session.closed {
		session.mu.Unlock()
		return nil, remoteError(errTransferClosed.Error())
	}
	received := session.received
	session.closed = true
	session.mu.Unlock()
	if received != session.size {
		p.removeUpload(session)
		session.abort()
		return nil, remoteError(fmt.Sprintf("upload is incomplete: received %d of %d bytes", received, session.size))
	}
	_ = session.writer.Close()
	select {
	case <-session.done:
	case <-time.After(transferFinishTimeout):
		p.removeUpload(session)
		session.abort()
		return nil, remoteError("upload did not finish in time")
	}
	p.removeUpload(session)
	session.mu.Lock()
	result, err := session.result, session.err
	session.mu.Unlock()
	if err != nil {
		return nil, remoteError(err.Error())
	}
	return map[string]any{
		"key":      result.Key,
		"hash":     result.Hash,
		"fsize":    result.Fsize,
		"mimeType": result.MimeType,
		"bucket":   session.bucket,
		"size":     session.size,
	}, nil
}

func (p *plugin) uploadAbort(values map[string]any) (any, *dbxpluginsdk.PluginError) {
	session := p.uploadSession(strings.TrimSpace(stringValue(values["uploadId"])))
	if session == nil {
		return map[string]any{"success": true}, nil
	}
	p.removeUpload(session)
	session.abort()
	return map[string]any{"success": true}, nil
}

// ---- download ----

func (p *plugin) downloadOpen(values map[string]any) (any, *dbxpluginsdk.PluginError) {
	client, pluginError := p.transferClient(values)
	if pluginError != nil {
		return nil, pluginError
	}
	bucket, err := argBucket(client, values)
	if err != nil {
		return nil, invalidParams(err.Error())
	}
	key, err := argKey(values, "key", "key")
	if err != nil {
		return nil, invalidParams(err.Error())
	}
	p.initTransfers()
	p.transfersMu.Lock()
	if len(p.downloads) >= maxConcurrentDownloads {
		p.transfersMu.Unlock()
		return nil, remoteError(fmt.Sprintf("at most %d downloads can run at once", maxConcurrentDownloads))
	}
	p.transfersMu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	stats, err := client.statObjects(ctx, bucket, []string{key})
	if err != nil {
		cancel()
		return nil, remoteError(err.Error())
	}
	if len(stats) == 0 || stats[0].Code != 200 {
		cancel()
		return nil, remoteError(fmt.Sprintf("Qiniu object not found: %s/%s", bucket, key))
	}
	info := stats[0].Data
	domain, err := client.resolveDomain(ctx, bucket, stringValue(values["domain"]))
	if err != nil {
		cancel()
		return nil, remoteError(err.Error())
	}
	body, contentType, _, err := client.openObject(ctx, bucket, key, domain, "")
	if err != nil {
		cancel()
		return nil, remoteError(err.Error())
	}
	session := &downloadSession{
		id:         newTransferID(),
		client:     client,
		body:       body,
		cancel:     cancel,
		size:       info.Fsize,
		lastActive: time.Now(),
	}
	p.transfersMu.Lock()
	p.downloads[session.id] = session
	p.transfersMu.Unlock()
	p.startTransferJanitor()
	if contentType == "" {
		contentType = info.MimeType
	}
	return map[string]any{
		"downloadId":  session.id,
		"size":        info.Fsize,
		"contentType": contentType,
		"etag":        info.Hash,
	}, nil
}

func (p *plugin) downloadRead(values map[string]any) (any, *dbxpluginsdk.PluginError) {
	length, err := argInt(values, "length", defaultDownloadChunk, 1, maxTransferChunkBytes)
	if err != nil {
		return nil, invalidParams(err.Error())
	}
	session := p.downloadSession(strings.TrimSpace(stringValue(values["downloadId"])))
	if session == nil {
		return nil, remoteError(errTransferNotFound.Error())
	}
	session.mu.Lock()
	closed := session.closed
	session.mu.Unlock()
	if closed {
		return nil, remoteError(errTransferClosed.Error())
	}
	buffer := make([]byte, length)
	read, readErr := io.ReadFull(session.body, buffer)
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		p.removeDownload(session)
		session.close()
		return nil, remoteError("download failed: " + readErr.Error())
	}
	data := buffer[:read]
	session.mu.Lock()
	session.sent += int64(read)
	sent := session.sent
	eof := errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) || (session.size >= 0 && sent >= session.size)
	session.lastActive = time.Now()
	session.mu.Unlock()
	if eof {
		session.close()
		p.removeDownload(session)
	}
	return map[string]any{
		"dataBase64": base64.StdEncoding.EncodeToString(data),
		"length":     read,
		"eof":        eof,
	}, nil
}

func (p *plugin) downloadClose(values map[string]any) (any, *dbxpluginsdk.PluginError) {
	session := p.downloadSession(strings.TrimSpace(stringValue(values["downloadId"])))
	if session != nil {
		p.removeDownload(session)
		session.close()
	}
	return map[string]any{"success": true}, nil
}
