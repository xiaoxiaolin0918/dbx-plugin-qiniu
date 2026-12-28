package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	dbxpluginsdk "github.com/t8y2/dbx/plugins/sdk/go/dbx-plugin-sdk"
)

// DBX's generic file manager talks to the plugin through the filesystem
// protocol: every call names the provider, the open connection and a URI
// under the provider's scheme. Qiniu is mapped onto that scheme as
// qiniu:/ (all buckets), qiniu://<bucket>/ (bucket root) and
// qiniu://<bucket>/<key>; directory entries keep a trailing slash.

const (
	filesystemProviderID = pluginID + ".filesystem"
	filesystemScheme     = "qiniu"
	// directoryContentType marks the zero-byte object that stands in for a
	// folder, the same convention other object-storage browsers use.
	directoryContentType = "application/x-directory"
	// filesystemTimeout stays below the host's own 30 s timeout for
	// read and mutation calls so the sidecar answers first.
	filesystemTimeout = 25 * time.Second
	// maxDeleteScanKeys bounds one recursive delete or directory rename.
	maxDeleteScanKeys = 100000
)

type fsLocation struct {
	bucket string
	key    string // no leading slash; a trailing slash marks a directory
	root   bool   // qiniu:/ — the bucket list
}

func parseFSURI(uri string) (fsLocation, error) {
	parsed, err := url.Parse(strings.TrimSpace(uri))
	if err != nil {
		return fsLocation{}, errors.New("invalid Qiniu filesystem URI")
	}
	if !strings.EqualFold(parsed.Scheme, filesystemScheme) {
		return fsLocation{}, fmt.Errorf("filesystem URI scheme %q is not handled by the Qiniu provider", parsed.Scheme)
	}
	bucket := strings.ToLower(parsed.Hostname())
	key := strings.TrimPrefix(parsed.Path, "/")
	if bucket == "" {
		if key != "" {
			return fsLocation{}, errors.New("Qiniu filesystem URI without a bucket cannot address an object")
		}
		return fsLocation{root: true}, nil
	}
	if !bucketNamePattern.MatchString(bucket) {
		return fsLocation{}, fmt.Errorf("invalid Qiniu bucket in URI: %q", bucket)
	}
	if len(key) > maxKeyBytes || hasControlCharacters(key) {
		return fsLocation{}, errors.New("Qiniu filesystem URI contains an invalid key")
	}
	return fsLocation{bucket: bucket, key: key}, nil
}

// isDirectory reports whether the location denotes a folder: the bucket
// list, a bucket root, or a key ending in the folder separator.
func (l fsLocation) isDirectory() bool {
	return l.root || l.key == "" || strings.HasSuffix(l.key, "/")
}

func (l fsLocation) child(name string) fsLocation {
	return fsLocation{bucket: l.bucket, key: l.key + name}
}

func (l fsLocation) uri() string {
	if l.root {
		return filesystemScheme + ":/"
	}
	link := url.URL{Scheme: filesystemScheme, Host: l.bucket, Path: "/" + l.key}
	return link.String()
}

func (l fsLocation) name() string {
	trimmed := strings.Trim(l.key, "/")
	if index := strings.LastIndex(trimmed, "/"); index >= 0 {
		return trimmed[index+1:]
	}
	if trimmed == "" {
		if l.key == "" {
			return l.bucket
		}
		// The slash-named pseudo folder ("//" or "docs//"): keys that
		// start right at the delimiter.
		return "/"
	}
	return trimmed
}

// fsEntry is one row of the host's file list.
type fsEntry struct {
	Name        string `json:"name"`
	URI         string `json:"uri"`
	Kind        string `json:"kind"`
	Size        int64  `json:"size,omitempty"`
	ModifiedAt  string `json:"modifiedAt,omitempty"`
	ContentType string `json:"contentType,omitempty"`
}

func directoryEntry(location fsLocation) fsEntry {
	return fsEntry{Name: location.name(), URI: location.uri(), Kind: "directory"}
}

func fileEntry(location fsLocation, size int64, contentType string, putTime int64) fsEntry {
	return fsEntry{
		Name:        location.name(),
		URI:         location.uri(),
		Kind:        "file",
		Size:        size,
		ModifiedAt:  formatPutTime(putTime),
		ContentType: contentType,
	}
}

// filesystemClient resolves the open connection for a host filesystem call
// after checking that the call targets this provider.
func (p *plugin) filesystemClient(values map[string]any) (*qiniuClient, *dbxpluginsdk.PluginError) {
	// The host always names the provider; the plugin's own workbench calls
	// the same methods without one, so only a mismatch is rejected.
	if providerID := stringValue(values["providerId"]); providerID != "" && providerID != filesystemProviderID {
		return nil, invalidParams("Unknown Qiniu filesystem provider")
	}
	return p.connectionForRequest(values)
}

// connectionForRequest resolves the open connection a host or workbench
// call names by connectionId. A single open connection is accepted without
// an id; an id that is not open yet falls back to the host-generated
// lifecycle payload, which lets the workbench recover after a sidecar
// restart without forcing the user to reopen the connection.
func (p *plugin) connectionForRequest(values map[string]any) (*qiniuClient, *dbxpluginsdk.PluginError) {
	connectionID := strings.TrimSpace(stringValue(values["connectionId"]))
	if connectionID != "" {
		if client := p.connectedClient(connectionID); client != nil {
			return client, nil
		}
		if lifecycle, ok := values["lifecycle"].(map[string]any); ok {
			if connection, ok := lifecycle["connection"].(map[string]any); ok && len(connection) > 0 {
				configuration, pluginError := parseConnectionConfig(map[string]any{"connection": connection})
				if pluginError != nil {
					return nil, remoteError(fmt.Sprintf("Qiniu lifecycle connection is invalid: %s", pluginError.Message))
				}
				return newClient(configuration), nil
			}
		}
		return nil, remoteError("Qiniu Kodo connection is not open; reopen the connection in DBX")
	}
	p.mutex.RLock()
	var only *qiniuClient
	count := 0
	for _, client := range p.clients {
		only = client
		count++
	}
	p.mutex.RUnlock()
	if count == 1 {
		return only, nil
	}
	return nil, invalidParams("Missing connection id")
}

func filesystemContext() (context.Context, context.CancelFunc) {
	return requestContext(filesystemTimeout)
}

// ---- filesystem/list ----

func (p *plugin) fsList(values map[string]any) (any, *dbxpluginsdk.PluginError) {
	client, pluginError := p.filesystemClient(values)
	if pluginError != nil {
		return nil, pluginError
	}
	uri := strings.TrimSpace(stringValue(values["uri"]))
	location := fsLocation{root: true}
	if uri != "" {
		parsed, err := parseFSURI(uri)
		if err != nil {
			return nil, invalidParams(err.Error())
		}
		location = parsed
	}
	limit := intValueOr(values["limit"], 200)
	if limit < 1 {
		limit = 1
	}
	if limit > 1000 {
		limit = 1000
	}
	cursor := strings.TrimSpace(stringValue(values["cursor"]))
	ctx, cancel := filesystemContext()
	defer cancel()

	entries := make([]fsEntry, 0)
	nextCursor := ""
	if location.root {
		buckets, err := client.listBuckets(ctx, "")
		if err != nil {
			return nil, remoteError(err.Error())
		}
		// Buckets come back sorted, so the last name on a page is a valid
		// cursor for the next one.
		for _, bucket := range buckets {
			if cursor != "" && bucket <= cursor {
				continue
			}
			if len(entries) >= limit {
				nextCursor = entries[len(entries)-1].Name
				break
			}
			entries = append(entries, directoryEntry(fsLocation{bucket: bucket}))
		}
	} else {
		if !location.isDirectory() {
			return nil, invalidParams("Qiniu filesystem URI is a file, not a directory: " + location.uri())
		}
		page, marker, err := listLevel(ctx, client, location.bucket, location.key, cursor, limit)
		if err != nil {
			return nil, remoteError(err.Error())
		}
		entries = page
		nextCursor = marker
	}
	result := map[string]any{"entries": entries}
	if nextCursor != "" {
		result["nextCursor"] = nextCursor
	}
	return result, nil
}

// listLevel lists one directory level of a bucket with the delimiter and
// returns the page entries plus the continuation marker. Shared by the
// host's filesystem/list and the workbench's qiniu/list.
func listLevel(ctx context.Context, client *qiniuClient, bucket, prefix, cursor string, limit int) ([]fsEntry, string, error) {
	result, err := client.listObjects(ctx, bucket, prefix, "/", cursor, limit)
	if err != nil {
		return nil, "", err
	}
	entries := make([]fsEntry, 0, limit)
	seen := map[string]bool{}
	base := fsLocation{bucket: bucket, key: prefix}
	addDirectory := func(name, key string) {
		seen[name] = true
		entries = append(entries, directoryEntry(fsLocation{bucket: bucket, key: key}))
	}
	for _, folder := range result.CommonPrefixes {
		name := strings.TrimSuffix(strings.TrimPrefix(folder, prefix), "/")
		if name == "" {
			// Keys that start right at the delimiter ("/x" at a root,
			// "docs//y" under docs/) collapse into a slash-named pseudo
			// folder; surface it so those objects stay manageable.
			if !seen["/"] {
				addDirectory("/", folder)
			}
			continue
		}
		if !seen[name] {
			addDirectory(name, prefix+name+"/")
		}
	}
	for _, item := range result.Items {
		if item.Key == prefix {
			continue // the directory's own marker object
		}
		name := strings.TrimPrefix(item.Key, prefix)
		directory := strings.HasSuffix(name, "/")
		// A nested item means the server did not collapse it into a
		// common prefix; show its top-level folder instead.
		if index := strings.Index(name, "/"); index >= 0 {
			name, directory = name[:index], true
		}
		name = strings.TrimSuffix(name, "/")
		if name == "" {
			// The slash-named pseudo folder again: the item's key starts
			// with the delimiter ("/x" or the "/" marker itself).
			if !seen["/"] {
				addDirectory("/", prefix+"/")
			}
			continue
		}
		if directory {
			if !seen[name] {
				addDirectory(name, prefix+name+"/")
			}
			continue
		}
		seen[name] = true
		entries = append(entries, fileEntry(base.child(name), item.Fsize, item.MimeType, item.PutTime))
	}
	nextCursor := result.Marker
	// Qiniu's limit counts prefixes and items together, but the host
	// rejects a page longer than the requested limit, so trim and
	// continue from the last entry kept.
	if len(entries) > limit {
		kept := entries[limit-1]
		entries = entries[:limit]
		resume, _ := parseFSURI(kept.URI)
		nextCursor = resume.key
	}
	return entries, nextCursor, nil
}

// ---- filesystem/read ----

func (p *plugin) fsRead(values map[string]any) (any, *dbxpluginsdk.PluginError) {
	client, pluginError := p.filesystemClient(values)
	if pluginError != nil {
		return nil, pluginError
	}
	location, err := parseFSURI(stringValue(values["uri"]))
	if err != nil || location.root || location.key == "" {
		return nil, invalidParams("A Qiniu file URI is required")
	}
	if location.isDirectory() {
		return nil, invalidParams("Qiniu filesystem URI is a directory, not a file: " + location.uri())
	}
	maxBytes := int64(intValueOr(values["maxBytes"], 256*1024))
	if maxBytes < 1 {
		maxBytes = 1
	}
	if maxBytes > 4<<20 {
		maxBytes = 4 << 20
	}
	ctx, cancel := filesystemContext()
	defer cancel()
	stats, err := client.statObjects(ctx, location.bucket, []string{location.key})
	if err != nil {
		return nil, remoteError(err.Error())
	}
	if len(stats) == 0 || stats[0].Code != 200 {
		return nil, remoteError(fmt.Sprintf("Qiniu object not found: %s/%s", location.bucket, location.key))
	}
	info := stats[0].Data
	readBytes := info.Fsize
	if readBytes > maxBytes {
		readBytes = maxBytes
	}
	byteRange := ""
	if readBytes > 0 {
		byteRange = fmt.Sprintf("bytes=0-%d", readBytes-1)
	}
	domain, err := client.resolveDomain(ctx, location.bucket, stringValue(values["domain"]))
	if err != nil {
		return nil, remoteError(err.Error())
	}
	body, contentType, _, err := client.openObject(ctx, location.bucket, location.key, domain, byteRange)
	if err != nil {
		return nil, remoteError(err.Error())
	}
	defer body.Close()
	data, err := readAllBounded(body, readBytes)
	if err != nil {
		return nil, remoteError("read object failed: " + err.Error())
	}
	if contentType == "" {
		contentType = info.MimeType
	}
	return map[string]any{
		"dataBase64":  base64.StdEncoding.EncodeToString(data),
		"contentType": contentType,
		"truncated":   info.Fsize > int64(len(data)),
		"etag":        info.Hash,
	}, nil
}

// ---- filesystem/write ----

func (p *plugin) fsWrite(values map[string]any) (any, *dbxpluginsdk.PluginError) {
	client, pluginError := p.filesystemClient(values)
	if pluginError != nil {
		return nil, pluginError
	}
	location, err := parseFSURI(stringValue(values["uri"]))
	if err != nil || location.root || location.key == "" || location.isDirectory() {
		return nil, invalidParams("A Qiniu file URI is required")
	}
	if err := client.requireWritable(); err != nil {
		return nil, remoteError(err.Error())
	}
	data, err := base64.StdEncoding.DecodeString(stringValue(values["dataBase64"]))
	if err != nil {
		return nil, invalidParams("dataBase64 is not valid base64")
	}
	if int64(len(data)) > 4<<20 {
		return nil, invalidParams("Inline writes are limited to 4 MiB")
	}
	overwrite := boolValue(values["overwrite"])
	etag := strings.TrimSpace(stringValue(values["etag"]))
	ctx, cancel := filesystemContext()
	defer cancel()

	stats, err := client.statObjects(ctx, location.bucket, []string{location.key})
	if err != nil {
		return nil, remoteError(err.Error())
	}
	exists := len(stats) > 0 && stats[0].Code == 200
	if exists && !overwrite {
		return nil, remoteError(fmt.Sprintf("Qiniu object already exists: %s/%s (overwrite is not enabled)", location.bucket, location.key))
	}
	if etag != "" && exists && stats[0].Data.Hash != etag {
		return nil, remoteError("Qiniu object changed since it was read; refresh and retry")
	}
	mimeType := ""
	if exists {
		mimeType = strings.TrimSpace(stats[0].Data.MimeType)
	}
	if mimeType == "" {
		mimeType = mimeTypeForPath(location.key)
		if mimeType == "application/octet-stream" {
			mimeType = guessMIMEType(data, mimeType)
		}
	}
	if _, err := client.uploadObject(ctx, location.bucket, location.key, uploadSource{content: data, size: int64(len(data))}, mimeType, true); err != nil {
		return nil, remoteError(err.Error())
	}
	return map[string]any{
		"success": true,
		"entry":   fileEntry(location, int64(len(data)), mimeType, time.Now().UnixNano()/100),
	}, nil
}

// ---- filesystem/createDirectory ----

func (p *plugin) fsCreateDirectory(values map[string]any) (any, *dbxpluginsdk.PluginError) {
	client, pluginError := p.filesystemClient(values)
	if pluginError != nil {
		return nil, pluginError
	}
	location, err := parseFSURI(stringValue(values["uri"]))
	if err != nil || location.root || location.key == "" {
		return nil, invalidParams("A Qiniu directory URI is required")
	}
	if err := client.requireWritable(); err != nil {
		return nil, remoteError(err.Error())
	}
	if !strings.HasSuffix(location.key, "/") {
		location.key += "/"
	}
	ctx, cancel := filesystemContext()
	defer cancel()
	if _, err := client.uploadObject(ctx, location.bucket, location.key, uploadSource{content: []byte{}, size: 0}, directoryContentType, true); err != nil {
		return nil, remoteError(err.Error())
	}
	client.invalidateFolders(location.bucket, parentPrefix(location.key))
	return map[string]any{"success": true, "message": "Directory created", "entry": directoryEntry(location)}, nil
}

// resolveDirectory promotes a location written without its trailing slash
// to the folder form when the key is not a file but names a folder, either
// through its marker object or through objects stored beneath it.
func resolveDirectory(ctx context.Context, client *qiniuClient, location fsLocation) (fsLocation, bool, error) {
	if location.isDirectory() {
		return location, true, nil
	}
	stats, err := client.statObjects(ctx, location.bucket, []string{location.key})
	if err != nil {
		return location, false, err
	}
	if len(stats) > 0 && stats[0].Code == 200 {
		return location, false, nil
	}
	folder := location
	folder.key += "/"
	result, err := client.listObjects(ctx, folder.bucket, folder.key, "", "", 1)
	if err != nil {
		return location, false, err
	}
	if len(result.Items) > 0 {
		return folder, true, nil
	}
	return location, false, nil
}

// ---- filesystem/delete ----

func (p *plugin) fsDelete(values map[string]any) (any, *dbxpluginsdk.PluginError) {
	client, pluginError := p.filesystemClient(values)
	if pluginError != nil {
		return nil, pluginError
	}
	location, err := parseFSURI(stringValue(values["uri"]))
	if err != nil || location.root || location.key == "" {
		return nil, invalidParams("Qiniu cannot delete a bucket root; delete objects inside it")
	}
	if err := client.requireWritable(); err != nil {
		return nil, remoteError(err.Error())
	}
	recursive := boolValue(values["recursive"])
	ctx, cancel := filesystemContext()
	defer cancel()

	location, isDirectory, err := resolveDirectory(ctx, client, location)
	if err != nil {
		return nil, remoteError(err.Error())
	}
	if !isDirectory {
		results, err := client.deleteObjects(ctx, location.bucket, []string{location.key})
		if err != nil {
			return nil, remoteError(err.Error())
		}
		if len(results) == 0 || results[0].Code != 200 {
			return nil, remoteError(fmt.Sprintf("Qiniu object not found: %s/%s", location.bucket, location.key))
		}
		client.invalidateFolders(location.bucket, parentPrefix(location.key))
		return map[string]any{"success": true, "message": "Deleted " + location.key}, nil
	}

	keys, err := collectPrefix(ctx, client, location.bucket, location.key)
	if err != nil {
		return nil, remoteError(err.Error())
	}
	if len(keys) == 0 {
		return nil, remoteError(fmt.Sprintf("Qiniu directory is empty or does not exist: %s/%s", location.bucket, location.key))
	}
	// Only the folder marker counts as an empty directory.
	if !recursive && !(len(keys) == 1 && keys[0] == location.key) {
		return nil, remoteError("Qiniu directory is not empty; recursive delete is required")
	}
	if err := deleteKeys(ctx, client, location.bucket, keys); err != nil {
		return nil, remoteError(err.Error())
	}
	client.invalidateFolders(location.bucket, parentPrefix(location.key))
	return map[string]any{"success": true, "message": fmt.Sprintf("Deleted %d objects under %s", len(keys), location.key)}, nil
}

// ---- filesystem/rename ----

func (p *plugin) fsRename(values map[string]any) (any, *dbxpluginsdk.PluginError) {
	client, pluginError := p.filesystemClient(values)
	if pluginError != nil {
		return nil, pluginError
	}
	source, err := parseFSURI(stringValue(values["sourceUri"]))
	if err != nil || source.root || source.key == "" {
		return nil, invalidParams("A Qiniu source URI is required")
	}
	target, err := parseFSURI(stringValue(values["targetUri"]))
	if err != nil || target.root || target.key == "" {
		return nil, invalidParams("A Qiniu target URI is required")
	}
	if err := client.requireWritable(); err != nil {
		return nil, remoteError(err.Error())
	}
	overwrite := boolValue(values["overwrite"])
	if source.bucket == target.bucket && source.key == target.key {
		return nil, remoteError("Qiniu source and target are the same")
	}
	ctx, cancel := filesystemContext()
	defer cancel()

	source, sourceIsDirectory, err := resolveDirectory(ctx, client, source)
	if err != nil {
		return nil, remoteError(err.Error())
	}
	if !sourceIsDirectory {
		if target.isDirectory() {
			target = fsLocation{bucket: target.bucket, key: target.key + source.name()}
		}
		stats, err := client.statObjects(ctx, source.bucket, []string{source.key})
		if err != nil {
			return nil, remoteError(err.Error())
		}
		if len(stats) == 0 || stats[0].Code != 200 {
			return nil, remoteError(fmt.Sprintf("Qiniu object not found: %s/%s", source.bucket, source.key))
		}
		if err := client.moveObject(ctx, source.bucket, source.key, target.bucket, target.key, overwrite); err != nil {
			return nil, remoteError(err.Error())
		}
		info := stats[0].Data
		client.invalidateFolders(source.bucket, parentPrefix(source.key))
		client.invalidateFolders(target.bucket, parentPrefix(target.key))
		return map[string]any{"success": true, "message": "Renamed to " + target.key, "entry": fileEntry(target, info.Fsize, info.MimeType, info.PutTime)}, nil
	}

	if !target.isDirectory() {
		target.key += "/"
	}
	keys, err := collectPrefix(ctx, client, source.bucket, source.key)
	if err != nil {
		return nil, remoteError(err.Error())
	}
	if len(keys) == 0 {
		return nil, remoteError(fmt.Sprintf("Qiniu directory is empty or does not exist: %s/%s", source.bucket, source.key))
	}
	moves := make([][2]string, 0, len(keys))
	for _, key := range keys {
		moves = append(moves, [2]string{key, target.key + strings.TrimPrefix(key, source.key)})
	}
	// Copy in batches, then delete the sources so a failure midway leaves
	// the original intact rather than half-moving the tree.
	for start := 0; start < len(moves); start += maxBatchKeys {
		end := min(start+maxBatchKeys, len(moves))
		for _, move := range moves[start:end] {
			if err := client.copyObject(ctx, source.bucket, move[0], target.bucket, move[1], overwrite); err != nil {
				return nil, remoteError(err.Error())
			}
		}
	}
	if err := deleteKeys(ctx, client, source.bucket, keys); err != nil {
		return nil, remoteError(err.Error())
	}
	client.invalidateFolders(source.bucket, parentPrefix(source.key))
	client.invalidateFolders(target.bucket, parentPrefix(target.key))
	return map[string]any{"success": true, "message": fmt.Sprintf("Renamed %d objects to %s", len(keys), target.key), "entry": directoryEntry(target)}, nil
}

// collectPrefix lists every key under a directory prefix, including the
// optional folder marker, across as many pages as needed.
func collectPrefix(ctx context.Context, client *qiniuClient, bucket, prefix string) ([]string, error) {
	keys := make([]string, 0)
	marker := ""
	for {
		result, err := client.listObjects(ctx, bucket, prefix, "", marker, 1000)
		if err != nil {
			return nil, err
		}
		for _, item := range result.Items {
			keys = append(keys, item.Key)
		}
		if len(keys) > maxDeleteScanKeys {
			return nil, fmt.Errorf("directory has more than %d objects; delete or rename in smaller parts", maxDeleteScanKeys)
		}
		if result.Marker == "" {
			return keys, nil
		}
		marker = result.Marker
	}
}

func deleteKeys(ctx context.Context, client *qiniuClient, bucket string, keys []string) error {
	for start := 0; start < len(keys); start += maxBatchKeys {
		end := min(start+maxBatchKeys, len(keys))
		results, err := client.deleteObjects(ctx, bucket, keys[start:end])
		if err != nil {
			return err
		}
		for index, entry := range results {
			if entry.Code != 200 && entry.Code != 612 {
				return fmt.Errorf("delete failed for %s: HTTP %d %s", keys[start+index], entry.Code, entry.Data.Error)
			}
		}
	}
	return nil
}
