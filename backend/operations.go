package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	clientv1 "github.com/qiniu/go-sdk/v7/client"
	"github.com/qiniu/go-sdk/v7/storage"
)

// uploadResult mirrors the returnBody requested by uploadObject so the tool
// can report the stored key, hash, size and MIME type in one response.
type uploadResult struct {
	Key      string `json:"key"`
	Hash     string `json:"hash"`
	Fsize    string `json:"fsize"`
	MimeType string `json:"mimeType"`
}

type uploadSource struct {
	localPath string
	content   []byte
	size      int64
}

// errObjectExists marks the Qiniu 614 response so upload/copy/move can
// suggest overwrite=true instead of printing a bare code.
var errObjectExists = errors.New("object already exists (pass overwrite=true to replace it)")

func (c *qiniuClient) listObjects(ctx context.Context, bucket, prefix, delimiter, marker string, limit int) (*storage.ListFilesRet, error) {
	result, _, err := c.bm.ListFilesWithContext(ctx, bucket,
		storage.ListInputOptionsPrefix(prefix),
		storage.ListInputOptionsDelimiter(delimiter),
		storage.ListInputOptionsMarker(marker),
		storage.ListInputOptionsLimit(limit),
	)
	if err != nil {
		return nil, objectError("list objects failed", err)
	}
	return result, nil
}

func (c *qiniuClient) statObjects(ctx context.Context, bucket string, keys []string) ([]storage.BatchOpRet, error) {
	return c.batch(ctx, bucket, keys, "stat")
}

func (c *qiniuClient) deleteObjects(ctx context.Context, bucket string, keys []string) ([]storage.BatchOpRet, error) {
	return c.batch(ctx, bucket, keys, "delete")
}

// batch runs one /batch call for up to maxBatchKeys keys of a single bucket.
func (c *qiniuClient) batch(ctx context.Context, bucket string, keys []string, operation string) ([]storage.BatchOpRet, error) {
	if len(keys) == 0 {
		return nil, errors.New("keys is required")
	}
	if len(keys) > maxBatchKeys {
		return nil, fmt.Errorf("at most %d keys per call", maxBatchKeys)
	}
	operations := make([]string, 0, len(keys))
	for _, key := range keys {
		operations = append(operations, "/"+operation+"/"+storage.EncodedEntry(bucket, key))
	}
	results, err := c.bm.BatchWithContext(ctx, bucket, operations)
	if err != nil {
		return nil, objectError(operation+" failed", err)
	}
	return results, nil
}

func (c *qiniuClient) copyObject(ctx context.Context, srcBucket, srcKey, dstBucket, dstKey string, force bool) error {
	return runMoveLike(ctx, "copy", func() error { return c.bm.Copy(srcBucket, srcKey, dstBucket, dstKey, force) })
}

func (c *qiniuClient) moveObject(ctx context.Context, srcBucket, srcKey, dstBucket, dstKey string, force bool) error {
	return runMoveLike(ctx, "move", func() error { return c.bm.Move(srcBucket, srcKey, dstBucket, dstKey, force) })
}

func runMoveLike(ctx context.Context, op string, call func() error) error {
	_, err := runWithContext(ctx, func() (struct{}, error) {
		return struct{}{}, call()
	})
	return objectError(op+" failed", err)
}

func (c *qiniuClient) fetchURL(ctx context.Context, resURL, bucket, key string) (storage.FetchRet, error) {
	result, err := runWithContext(ctx, func() (storage.FetchRet, error) {
		if key == "" {
			return c.bm.FetchWithoutKey(resURL, bucket)
		}
		return c.bm.Fetch(resURL, bucket, key)
	})
	if err != nil {
		return storage.FetchRet{}, objectError("fetch failed", err)
	}
	if result.Key == "" {
		result.Key = key
	}
	return result, nil
}

// uploadToken builds a one-hour upload credential scoped to one object.
// Without overwrite the policy is insert-only so the server rejects a
// replacement instead of the client having to check first.
func (c *qiniuClient) uploadToken(bucket, key string, overwrite bool) string {
	policy := storage.PutPolicy{
		Scope:      bucket + ":" + key,
		Expires:    uint64(time.Now().Add(time.Hour).Unix()),
		ReturnBody: `{"key":"$(key)","hash":"$(etag)","fsize":"$(fsize)","mimeType":"$(mimeType)"}`,
	}
	if !overwrite {
		policy.InsertOnly = 1
	}
	return policy.UploadToken(c.mac)
}

func uploadExtra(mimeType string) *storage.PutExtra {
	extra := &storage.PutExtra{}
	if mimeType != "" {
		extra.MimeType = mimeType
	}
	return extra
}

func (c *qiniuClient) uploadObject(ctx context.Context, bucket, key string, source uploadSource, mimeType string, overwrite bool) (uploadResult, error) {
	if err := c.requireWritable(); err != nil {
		return uploadResult{}, err
	}
	token := c.uploadToken(bucket, key, overwrite)
	extra := uploadExtra(mimeType)
	var result uploadResult
	var err error
	if source.localPath != "" {
		err = c.uploader.PutFile(ctx, &result, token, key, source.localPath, extra)
	} else {
		err = c.uploader.Put(ctx, &result, token, key, bytes.NewReader(source.content), source.size, extra)
	}
	if err != nil {
		return uploadResult{}, objectError("upload failed", err)
	}
	return result, nil
}

// uploadReader streams a body of known length straight into a form upload,
// so the workbench can pipe chunks from the host without buffering the file
// on disk. The reader is consumed before the call returns.
func (c *qiniuClient) uploadReader(ctx context.Context, bucket, key string, reader io.Reader, size int64, mimeType string, overwrite bool) (uploadResult, error) {
	if err := c.requireWritable(); err != nil {
		return uploadResult{}, err
	}
	var result uploadResult
	err := c.uploader.Put(ctx, &result, c.uploadToken(bucket, key, overwrite), key, reader, size, uploadExtra(mimeType))
	if err != nil {
		return uploadResult{}, objectError("upload failed", err)
	}
	return result, nil
}

// objectError turns SDK errors into tool-facing messages and maps the 614
// "file exists" response onto errObjectExists.
func objectError(op string, err error) error {
	if err == nil {
		return nil
	}
	var info *clientv1.ErrorInfo
	if errors.As(err, &info) && info.Code == 614 {
		return fmt.Errorf("%s: %w", op, errObjectExists)
	}
	return wrapCall(op, err)
}

// validateHTTPURL accepts absolute http(s) URLs only; Qiniu fetch and CDN
// endpoints reject anything else and the plugin should not forward them.
func validateHTTPURL(raw, label string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return "", fmt.Errorf("%s must be an absolute http(s) URL", label)
	}
	return parsed.String(), nil
}

// resolveLocalReadPath validates a local file that will be uploaded.
func resolveLocalReadPath(raw string) (string, int64, error) {
	path := strings.TrimSpace(raw)
	if path == "" {
		return "", 0, errors.New("local_path is required when content is not provided")
	}
	if !filepath.IsAbs(path) {
		return "", 0, errors.New("local_path must be absolute")
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", 0, fmt.Errorf("local_path is not readable: %w", err)
	}
	if info.IsDir() {
		return "", 0, errors.New("local_path must be a file, not a directory")
	}
	if info.Size() > maxFileUploadBytes {
		return "", 0, fmt.Errorf("local_path exceeds the %d MiB form-upload limit", maxFileUploadBytes>>20)
	}
	return path, info.Size(), nil
}

// resolveLocalWritePath validates the destination of a download. Existing
// files are only replaced when overwrite is set.
func resolveLocalWritePath(raw string, overwrite bool) (string, error) {
	path := strings.TrimSpace(raw)
	if path == "" {
		return "", errors.New("save_path is required when content is requested as a file")
	}
	if !filepath.IsAbs(path) {
		return "", errors.New("save_path must be absolute")
	}
	if _, err := os.Stat(path); err == nil && !overwrite {
		return "", fmt.Errorf("save_path already exists: %s (pass overwrite=true to replace it)", path)
	}
	return path, nil
}

func mimeTypeForPath(path string) string {
	if detected := mime.TypeByExtension(strings.ToLower(filepath.Ext(path))); detected != "" {
		return detected
	}
	return "application/octet-stream"
}

func guessMIMEType(content []byte, fallback string) string {
	detected := http.DetectContentType(content)
	if strings.HasPrefix(detected, "text/") {
		if !strings.Contains(detected, "charset") {
			detected += "; charset=utf-8"
		}
		return detected
	}
	if detected != "" {
		return detected
	}
	return fallback
}

// readAllBounded reads at most limit bytes, so a server that ignores the
// Range header still cannot push more than the caller asked for.
func readAllBounded(reader io.Reader, limit int64) ([]byte, error) {
	if limit <= 0 {
		return []byte{}, nil
	}
	return io.ReadAll(io.LimitReader(reader, limit))
}

func (c *qiniuClient) readLocalFile(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("file exceeds the %d MiB inline limit", limit>>20)
	}
	return data, nil
}
