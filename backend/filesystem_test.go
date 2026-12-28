package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	dbxpluginsdk "github.com/t8y2/dbx/plugins/sdk/go/dbx-plugin-sdk"
)

// fsCall runs a host filesystem method through the JSON-RPC router with the
// provider and connection fields DBX attaches, then round-trips the result
// through JSON so the field names the host validates are what is checked.
func fsCall(t *testing.T, client *qiniuClient, method string, params map[string]any) (map[string]any, *dbxpluginsdk.PluginError) {
	t.Helper()
	for key, value := range map[string]any{"providerId": filesystemProviderID, "connectionId": "c1"} {
		if _, exists := params[key]; !exists {
			params[key] = value
		}
	}
	payload, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	p := &plugin{clients: map[string]*qiniuClient{"c1": client}}
	result, pluginError := p.Handle(dbxpluginsdk.RequestContext{}, method, payload, nil)
	if pluginError != nil {
		return nil, pluginError
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	return decoded, nil
}

type fsRow struct {
	name string
	uri  string
	kind string
}

func fsRows(t *testing.T, result map[string]any) []fsRow {
	t.Helper()
	raw, _ := json.Marshal(result["entries"])
	var entries []map[string]any
	if err := json.Unmarshal(raw, &entries); err != nil {
		t.Fatalf("entries: %v", err)
	}
	rows := make([]fsRow, 0, len(entries))
	for _, entry := range entries {
		rows = append(rows, fsRow{name: entry["name"].(string), uri: entry["uri"].(string), kind: entry["kind"].(string)})
	}
	return rows
}

func newFilesystemClient(t *testing.T) (*fakeQiniu, *qiniuClient) {
	t.Helper()
	fake := newFakeQiniu(t)
	client := newTestClient(t, fake, connectionConfig{domain: fake.host()})
	return fake, client
}

func TestFSURIRoundTrip(t *testing.T) {
	for _, key := range []string{"docs/a.txt", "dir/", "with space/ünïcode/文件 名.png", "q?u&e#ry.txt", "a+b=c.txt"} {
		location := fsLocation{bucket: "bucket-a", key: key}
		parsed, err := parseFSURI(location.uri())
		if err != nil || parsed.bucket != "bucket-a" || parsed.key != key {
			t.Errorf("round trip failed for %q: %+v %v (uri %s)", key, parsed, err, location.uri())
		}
	}
	root, err := parseFSURI("qiniu:/")
	if err != nil || !root.root {
		t.Errorf("root URI: %+v %v", root, err)
	}
	if _, err := parseFSURI("s3://bucket-a/x"); err == nil {
		t.Error("foreign scheme accepted")
	}
	if _, err := parseFSURI("qiniu://a/x"); err == nil {
		t.Error("invalid bucket accepted")
	}
	if got := (fsLocation{bucket: "bucket-a", key: "docs/sub/"}).name(); got != "sub" {
		t.Errorf("directory name: %q", got)
	}
}

func TestFilesystemListRootBuckets(t *testing.T) {
	fake, client := newFilesystemClient(t)
	fake.put("bucket-b", "readme.txt", "b", "text/plain")
	result, pluginError := fsCall(t, client, "filesystem/list", map[string]any{"uri": "qiniu:/", "limit": 1})
	if pluginError != nil {
		t.Fatalf("list root: %s", pluginError.Message)
	}
	rows := fsRows(t, result)
	if len(rows) != 1 || rows[0] != (fsRow{name: "bucket-a", uri: "qiniu://bucket-a/", kind: "directory"}) {
		t.Fatalf("unexpected root page: %+v", rows)
	}
	if result["nextCursor"] != "bucket-a" {
		t.Fatalf("cursor: %v", result["nextCursor"])
	}
	result, pluginError = fsCall(t, client, "filesystem/list", map[string]any{"uri": "qiniu:/", "limit": 1, "cursor": "bucket-a"})
	if pluginError != nil {
		t.Fatalf("list root page 2: %s", pluginError.Message)
	}
	if rows := fsRows(t, result); len(rows) != 1 || rows[0].name != "bucket-b" || result["nextCursor"] != nil {
		t.Fatalf("unexpected second page: %+v %v", rows, result["nextCursor"])
	}
	// An empty uri falls back to the manifest root.
	result, pluginError = fsCall(t, client, "filesystem/list", map[string]any{"uri": ""})
	if pluginError != nil || len(fsRows(t, result)) != 2 {
		t.Fatalf("empty uri must list buckets: %v %+v", pluginError, result)
	}
}

func TestFilesystemListDirectory(t *testing.T) {
	fake, client := newFilesystemClient(t)
	fake.put("bucket-a", "top.txt", "t", "text/plain")
	fake.put("bucket-a", "docs/sub/x.txt", "x", "text/plain")
	fake.put("bucket-a", "docs/2024/y.txt", "y", "text/plain")
	fake.put("bucket-a", "docs/old/", "", "application/x-directory")
	fake.put("bucket-a", "docs/deep/nested/file.bin", "z", "application/octet-stream")

	result, pluginError := fsCall(t, client, "filesystem/list", map[string]any{"uri": "qiniu://bucket-a/", "limit": 200})
	if pluginError != nil {
		t.Fatalf("list bucket: %s", pluginError.Message)
	}
	rows := fsRows(t, result)
	if len(rows) != 2 {
		t.Fatalf("bucket root should show docs and top.txt only: %+v", rows)
	}
	if rows[0].name != "docs" || rows[0].kind != "directory" || rows[0].uri != "qiniu://bucket-a/docs/" {
		t.Errorf("docs entry: %+v", rows[0])
	}
	if rows[1].name != "top.txt" || rows[1].kind != "file" || rows[1].uri != "qiniu://bucket-a/top.txt" {
		t.Errorf("top.txt entry: %+v", rows[1])
	}

	result, pluginError = fsCall(t, client, "filesystem/list", map[string]any{"uri": "qiniu://bucket-a/docs/"})
	if pluginError != nil {
		t.Fatalf("list docs: %s", pluginError.Message)
	}
	rows = fsRows(t, result)
	byName := map[string]fsRow{}
	for _, row := range rows {
		byName[row.name] = row
		if strings.Contains(row.name, "/") {
			t.Errorf("entry name must be a single segment: %+v", row)
		}
	}
	for _, directory := range []string{"sub", "2024", "old", "deep"} {
		if byName[directory].kind != "directory" || !strings.HasSuffix(byName[directory].uri, "qiniu://bucket-a/docs/"+directory+"/") {
			t.Errorf("missing directory %s: %+v", directory, byName)
		}
	}
	for _, file := range []string{"a.txt", "b.bin"} {
		if byName[file].kind != "file" {
			t.Errorf("missing file %s: %+v", file, byName)
		}
	}
	if len(rows) != 6 {
		t.Errorf("marker object and common prefix must collapse into one entry: %+v", rows)
	}
	if _, paged := result["nextCursor"]; paged {
		t.Errorf("no paging expected: %v", result["nextCursor"])
	}

	// Server-side paging continues from the returned marker.
	fake.mu.Lock()
	fake.pageSize = 2
	fake.mu.Unlock()
	result, pluginError = fsCall(t, client, "filesystem/list", map[string]any{"uri": "qiniu://bucket-a/docs/", "limit": 2})
	if pluginError != nil || len(fsRows(t, result)) != 2 || result["nextCursor"] == nil {
		t.Fatalf("first page: %v %+v", pluginError, result)
	}
	seen := map[string]bool{}
	for _, row := range fsRows(t, result) {
		seen[row.name] = true
	}
	cursor := result["nextCursor"].(string)
	for cursor != "" {
		result, pluginError = fsCall(t, client, "filesystem/list", map[string]any{"uri": "qiniu://bucket-a/docs/", "limit": 2, "cursor": cursor})
		if pluginError != nil {
			t.Fatalf("page after %q: %s", cursor, pluginError.Message)
		}
		for _, row := range fsRows(t, result) {
			if seen[row.name] {
				t.Fatalf("cursor repeated entry %s", row.name)
			}
			seen[row.name] = true
		}
		next, _ := result["nextCursor"].(string)
		cursor = next
	}
	if len(seen) != 6 {
		t.Errorf("paged listing lost entries: %v", seen)
	}

	if _, pluginError := fsCall(t, client, "filesystem/list", map[string]any{"uri": "qiniu://bucket-a/docs/a.txt"}); pluginError == nil {
		t.Error("listing a file must fail")
	}
}

func TestFilesystemRead(t *testing.T) {
	fake, client := newFilesystemClient(t)
	result, pluginError := fsCall(t, client, "filesystem/read", map[string]any{"uri": "qiniu://bucket-a/docs/a.txt", "maxBytes": 5})
	if pluginError != nil {
		t.Fatalf("read: %s", pluginError.Message)
	}
	if decoded, _ := base64.StdEncoding.DecodeString(result["dataBase64"].(string)); string(decoded) != "hello" {
		t.Errorf("range read: %q", decoded)
	}
	if result["truncated"] != true || result["etag"] != "H11" || result["contentType"] != "text/plain" {
		t.Errorf("truncated read metadata: %+v", result)
	}
	result, pluginError = fsCall(t, client, "filesystem/read", map[string]any{"uri": "qiniu://bucket-a/docs/a.txt", "maxBytes": 4096})
	if pluginError != nil {
		t.Fatalf("full read: %s", pluginError.Message)
	}
	if decoded, _ := base64.StdEncoding.DecodeString(result["dataBase64"].(string)); string(decoded) != "hello world" || result["truncated"] != false {
		t.Errorf("full read: %q %v", decoded, result["truncated"])
	}
	for uri, expected := range map[string]string{
		"qiniu://bucket-a/docs/missing.txt": "not found",
		"qiniu://bucket-a/docs/":            "directory",
		"qiniu:/":                           "file URI",
	} {
		_, pluginError := fsCall(t, client, "filesystem/read", map[string]any{"uri": uri})
		if pluginError == nil || !strings.Contains(pluginError.Message, expected) {
			t.Errorf("read %s: expected %q, got %v", uri, expected, pluginError)
		}
	}
	fake.mu.Lock()
	fake.private["bucket-a"] = true
	fake.mu.Unlock()
	// Privacy is cached per client, so flip it on a fresh one.
	privateClient := newTestClient(t, fake, connectionConfig{domain: fake.host()})
	result, pluginError = fsCall(t, privateClient, "filesystem/read", map[string]any{"uri": "qiniu://bucket-a/docs/a.txt"})
	if pluginError != nil {
		t.Fatalf("private read must sign the download: %s", pluginError.Message)
	}
	signed := fake.recorded(t, "GET", "/docs/a.txt")
	if signed.query.Get("token") == "" {
		t.Error("private bucket download was not signed")
	}
}

func TestFilesystemWrite(t *testing.T) {
	fake, client := newFilesystemClient(t)
	uri := "qiniu://bucket-a/notes/" + "new file.txt"
	params := map[string]any{"uri": uri, "dataBase64": base64.StdEncoding.EncodeToString([]byte("saved content")), "create": true, "overwrite": false}
	result, pluginError := fsCall(t, client, "filesystem/write", params)
	if pluginError != nil {
		t.Fatalf("write: %s", pluginError.Message)
	}
	if result["success"] != true {
		t.Fatalf("write result: %+v", result)
	}
	stored := fake.object("bucket-a", "notes/new file.txt")
	if stored == nil || string(stored.data) != "saved content" {
		t.Fatalf("object not stored: %+v", stored)
	}
	if !strings.HasPrefix(stored.contentType, "text/plain") {
		t.Errorf("content type not inferred: %q", stored.contentType)
	}
	entry, _ := result["entry"].(map[string]any)
	if entry["kind"] != "file" || entry["uri"] != (fsLocation{bucket: "bucket-a", key: "notes/new file.txt"}).uri() || entry["size"] != float64(len("saved content")) {
		t.Errorf("write entry: %+v", entry)
	}

	params["overwrite"] = false
	if _, pluginError := fsCall(t, client, "filesystem/write", params); pluginError == nil || !strings.Contains(pluginError.Message, "already exists") {
		t.Errorf("overwrite must be required: %v", pluginError)
	}
	params["etag"] = "stale"
	params["overwrite"] = true
	if _, pluginError := fsCall(t, client, "filesystem/write", params); pluginError == nil || !strings.Contains(pluginError.Message, "changed") {
		t.Errorf("etag mismatch must be rejected: %v", pluginError)
	}
	params["etag"] = "H13"
	result, pluginError = fsCall(t, client, "filesystem/write", params)
	if pluginError != nil || result["success"] != true {
		t.Fatalf("overwrite with matching etag: %v %+v", pluginError, result)
	}
	if _, pluginError := fsCall(t, client, "filesystem/write", map[string]any{"uri": uri, "dataBase64": "!!!", "create": true}); pluginError == nil {
		t.Error("invalid base64 accepted")
	}
	if _, pluginError := fsCall(t, client, "filesystem/write", map[string]any{"uri": "qiniu://bucket-a/notes/", "dataBase64": "YQ==", "create": true}); pluginError == nil {
		t.Error("directory URI accepted for write")
	}
}

func TestFilesystemCreateDirectory(t *testing.T) {
	fake, client := newFilesystemClient(t)
	result, pluginError := fsCall(t, client, "filesystem/createDirectory", map[string]any{"uri": "qiniu://bucket-a/projects"})
	if pluginError != nil {
		t.Fatalf("createDirectory: %s", pluginError.Message)
	}
	marker := fake.object("bucket-a", "projects/")
	if marker == nil || marker.contentType != directoryContentType || len(marker.data) != 0 {
		t.Errorf("directory marker: %+v", marker)
	}
	entry, _ := result["entry"].(map[string]any)
	if entry["kind"] != "directory" || entry["uri"] != "qiniu://bucket-a/projects/" || entry["name"] != "projects" {
		t.Errorf("directory entry: %+v", entry)
	}
	// The new folder shows up in the listing of its parent.
	result, pluginError = fsCall(t, client, "filesystem/list", map[string]any{"uri": "qiniu://bucket-a/"})
	if pluginError != nil {
		t.Fatalf("list: %s", pluginError.Message)
	}
	found := false
	for _, row := range fsRows(t, result) {
		if row.name == "projects" && row.kind == "directory" {
			found = true
		}
	}
	if !found {
		t.Error("created directory missing from listing")
	}
}

func TestFilesystemDelete(t *testing.T) {
	fake, client := newFilesystemClient(t)
	fake.put("bucket-a", "docs/sub/deep.txt", "d", "text/plain")
	fake.put("bucket-a", "empty/", "", directoryContentType)

	if _, pluginError := fsCall(t, client, "filesystem/delete", map[string]any{"uri": "qiniu://bucket-a/docs/", "recursive": false}); pluginError == nil || !strings.Contains(pluginError.Message, "not empty") {
		t.Errorf("non-recursive delete of a non-empty directory must fail: %v", pluginError)
	}
	result, pluginError := fsCall(t, client, "filesystem/delete", map[string]any{"uri": "qiniu://bucket-a/empty/", "recursive": false})
	if pluginError != nil || result["success"] != true {
		t.Fatalf("marker-only directory should delete without recursive: %v %+v", pluginError, result)
	}
	if fake.object("bucket-a", "empty/") != nil {
		t.Error("marker object still present")
	}
	result, pluginError = fsCall(t, client, "filesystem/delete", map[string]any{"uri": "qiniu://bucket-a/docs/", "recursive": true})
	if pluginError != nil || !strings.Contains(result["message"].(string), "3 objects") {
		t.Fatalf("recursive delete: %v %+v", pluginError, result)
	}
	if keys := fake.keys("bucket-a"); len(keys) != 0 {
		t.Errorf("recursive delete left %v", keys)
	}
	if _, pluginError := fsCall(t, client, "filesystem/delete", map[string]any{"uri": "qiniu://bucket-a/docs/"}); pluginError == nil {
		t.Error("deleting an absent directory must fail")
	}
	if _, pluginError := fsCall(t, client, "filesystem/delete", map[string]any{"uri": "qiniu:/"}); pluginError == nil {
		t.Error("bucket root delete must fail")
	}
	fake.put("bucket-a", "solo.txt", "s", "text/plain")
	if result, pluginError = fsCall(t, client, "filesystem/delete", map[string]any{"uri": "qiniu://bucket-a/solo.txt", "recursive": false}); pluginError != nil || result["success"] != true {
		t.Fatalf("file delete: %v %+v", pluginError, result)
	}
	if _, pluginError := fsCall(t, client, "filesystem/delete", map[string]any{"uri": "qiniu://bucket-a/solo.txt"}); pluginError == nil || !strings.Contains(pluginError.Message, "not found") {
		t.Errorf("deleting a missing file must fail: %v", pluginError)
	}
}

func TestFilesystemRename(t *testing.T) {
	fake, client := newFilesystemClient(t)
	fake.put("bucket-a", "docs/sub/deep.txt", "d", "text/plain")
	fake.put("bucket-a", "docs/sub/", "", directoryContentType)
	fake.put("bucket-a", "docs/b.txt", "b", "text/plain")

	result, pluginError := fsCall(t, client, "filesystem/rename", map[string]any{"sourceUri": "qiniu://bucket-a/docs/a.txt", "targetUri": "qiniu://bucket-a/docs/renamed.txt", "overwrite": false})
	if pluginError != nil || result["success"] != true {
		t.Fatalf("file rename: %v %+v", pluginError, result)
	}
	if fake.object("bucket-a", "docs/a.txt") != nil || string(fake.object("bucket-a", "docs/renamed.txt").data) != "hello world" {
		t.Error("file rename did not move the object")
	}
	entry, _ := result["entry"].(map[string]any)
	if entry["uri"] != "qiniu://bucket-a/docs/renamed.txt" || entry["size"] != float64(11) {
		t.Errorf("rename entry: %+v", entry)
	}
	// A directory target keeps the file name.
	result, pluginError = fsCall(t, client, "filesystem/rename", map[string]any{"sourceUri": "qiniu://bucket-a/docs/renamed.txt", "targetUri": "qiniu://bucket-a/docs/sub/", "overwrite": false})
	if pluginError != nil || fake.object("bucket-a", "docs/sub/renamed.txt") == nil {
		t.Fatalf("rename into directory: %v %+v", pluginError, result)
	}
	if _, pluginError := fsCall(t, client, "filesystem/rename", map[string]any{"sourceUri": "qiniu://bucket-a/docs/b.txt", "targetUri": "qiniu://bucket-a/docs/sub/renamed.txt", "overwrite": false}); pluginError == nil || !strings.Contains(pluginError.Message, "exists") {
		t.Errorf("rename onto an existing target must fail without overwrite: %v", pluginError)
	}

	result, pluginError = fsCall(t, client, "filesystem/rename", map[string]any{"sourceUri": "qiniu://bucket-a/docs/sub", "targetUri": "qiniu://bucket-a/archive", "overwrite": false})
	if pluginError != nil || !strings.Contains(result["message"].(string), "3 objects") {
		t.Fatalf("directory rename: %v %+v", pluginError, result)
	}
	for _, key := range []string{"archive/", "archive/renamed.txt", "archive/deep.txt"} {
		if fake.object("bucket-a", key) == nil {
			t.Errorf("missing %s after directory rename", key)
		}
	}
	if keys := fake.keys("bucket-a"); len(keys) != 5 || fake.object("bucket-a", "docs/sub/") != nil {
		t.Errorf("directory rename left stale keys: %v", keys)
	}
	if _, pluginError := fsCall(t, client, "filesystem/rename", map[string]any{"sourceUri": "qiniu://bucket-a/docs/b.txt", "targetUri": "qiniu://bucket-a/docs/b.txt"}); pluginError == nil {
		t.Error("renaming onto itself must fail")
	}
}

func TestFilesystemGuards(t *testing.T) {
	fake, _ := newFilesystemClient(t)
	readOnly := newTestClient(t, fake, connectionConfig{readOnly: true, domain: fake.host()})
	for method, params := range map[string]map[string]any{
		"filesystem/write":           {"uri": "qiniu://bucket-a/x.txt", "dataBase64": "YQ=="},
		"filesystem/createDirectory": {"uri": "qiniu://bucket-a/d"},
		"filesystem/delete":          {"uri": "qiniu://bucket-a/docs/a.txt"},
		"filesystem/rename":          {"sourceUri": "qiniu://bucket-a/docs/a.txt", "targetUri": "qiniu://bucket-a/docs/z.txt"},
	} {
		if _, pluginError := fsCall(t, readOnly, method, params); pluginError == nil || !strings.Contains(pluginError.Message, "read-only") {
			t.Errorf("%s must be refused on a read-only connection: %v", method, pluginError)
		}
	}
	if fake.object("bucket-a", "docs/a.txt") == nil {
		t.Error("read-only connection mutated the store")
	}

	p := &plugin{clients: map[string]*qiniuClient{}}
	_, pluginError := p.Handle(dbxpluginsdk.RequestContext{}, "filesystem/list", json.RawMessage(`{"providerId":"`+filesystemProviderID+`","connectionId":"ghost","uri":"qiniu:/"}`), nil)
	if pluginError == nil || !strings.Contains(pluginError.Message, "not open") {
		t.Errorf("unknown connection must fail: %v", pluginError)
	}
	_, pluginError = p.Handle(dbxpluginsdk.RequestContext{}, "filesystem/list", json.RawMessage(`{"providerId":"other.files","connectionId":"x","uri":"qiniu:/"}`), nil)
	if pluginError == nil || !strings.Contains(pluginError.Message, "provider") {
		t.Errorf("foreign provider must fail: %v", pluginError)
	}
	if filesystemTimeout >= 30*time.Second {
		t.Errorf("filesystem calls must answer before the host's 30 s timeout: %s", filesystemTimeout)
	}
}

func TestParentPrefix(t *testing.T) {
	cases := map[string]string{
		"a/b/c.jpg": "a/b/",
		"a/b/":      "a/",
		"root.jpg":  "",
		"a/":        "",
		"":          "",
	}
	for key, want := range cases {
		if got := parentPrefix(key); got != want {
			t.Errorf("parentPrefix(%q) = %q, want %q", key, got, want)
		}
	}
}

// A file-heavy level pushes folders past the first page (key order
// interleaves them), so qiniu/list walks the level separately and merges
// folder stubs into every page — without duplicating them when the
// folder also lands on the page naturally.
func TestUIListMergesFoldersBeyondPage(t *testing.T) {
	fake, client := newFilesystemClient(t)
	for index := 0; index < 30; index++ {
		fake.put("bucket-a", fmt.Sprintf("Fg%03d.jpg", index), "x", "image/jpeg")
	}
	fake.put("bucket-a", "zeta/inner.txt", "x", "text/plain")

	result, pluginError := fsCall(t, client, "qiniu/list", map[string]any{"bucket": "bucket-a", "prefix": "", "limit": 10})
	if pluginError != nil {
		t.Fatalf("qiniu/list: %s", pluginError.Message)
	}
	rows := fsRows(t, result)
	// The fixture level also carries a docs/ folder; expect the page's 10
	// files plus both folders merged as stubs.
	if len(rows) != 12 {
		t.Fatalf("expected 10 files + 2 merged folders, got %d: %+v", len(rows), rows)
	}
	zeta := 0
	for index, row := range rows {
		if row.kind != "directory" {
			continue
		}
		if index < 10 {
			t.Fatalf("stub inserted among the page's files: %+v", rows)
		}
		if row.name == "zeta" {
			zeta++
			if row.uri != "qiniu://bucket-a/zeta/" {
				t.Fatalf("unexpected folder stub: %+v", row)
			}
		}
	}
	if zeta != 1 || result["foldersComplete"] != true {
		t.Fatalf("folder stubs: %d, foldersComplete: %v", zeta, result["foldersComplete"])
	}
	cursor, _ := result["nextCursor"].(string)
	if cursor == "" {
		t.Fatalf("a page of 10 out of 31 keys must continue: %v", result["nextCursor"])
	}

	// Page 2: the stub is merged again, exactly once.
	page2, pluginError := fsCall(t, client, "qiniu/list", map[string]any{"bucket": "bucket-a", "prefix": "", "limit": 10, "cursor": cursor})
	if pluginError != nil {
		t.Fatalf("page 2: %s", pluginError.Message)
	}
	stubs := 0
	for _, row := range fsRows(t, page2) {
		if row.name == "zeta" && row.kind == "directory" {
			stubs++
		}
	}
	if stubs != 1 {
		t.Fatalf("folder stub must appear exactly once per page, got %d: %+v", stubs, page2)
	}

	// Deleting the folder invalidates the walk, so a refresh stops
	// showing the stub immediately.
	if _, pluginError := fsCall(t, client, "filesystem/delete", map[string]any{"uri": "qiniu://bucket-a/zeta/", "recursive": true}); pluginError != nil {
		t.Fatalf("delete folder: %s", pluginError.Message)
	}
	refreshed, pluginError := fsCall(t, client, "qiniu/list", map[string]any{"bucket": "bucket-a", "prefix": "", "limit": 10})
	if pluginError != nil {
		t.Fatalf("refresh: %s", pluginError.Message)
	}
	for _, row := range fsRows(t, refreshed) {
		if row.name == "zeta" {
			t.Fatalf("deleted folder still merged after invalidation: %+v", refreshed)
		}
	}
}

// Regression: folder walk keys already include the prefix, so building
// stubs by appending them to the prefix doubled it ("docs/docs/x/") and
// every folder showed twice on nested levels.
func TestUIListNestedFolderStubsDoNotDuplicate(t *testing.T) {
	fake, client := newFilesystemClient(t)
	fake.put("bucket-a", "docs/协议/readme.md", "x", "text/markdown")
	fake.put("bucket-a", "docs/keep.txt", "x", "text/plain")

	result, pluginError := fsCall(t, client, "qiniu/list", map[string]any{"bucket": "bucket-a", "prefix": "docs/", "limit": 10})
	if pluginError != nil {
		t.Fatalf("qiniu/list nested: %s", pluginError.Message)
	}
	rows := fsRows(t, result)
	folders := 0
	for _, row := range rows {
		if row.kind != "directory" {
			continue
		}
		folders++
		if row.name != "协议" || row.uri != "qiniu://bucket-a/docs/%E5%8D%8F%E8%AE%AE/" {
			t.Fatalf("unexpected folder entry: %+v", row)
		}
	}
	if folders != 1 {
		t.Fatalf("folder must appear exactly once, got %d: %+v", folders, rows)
	}
	files := 0
	for _, row := range rows {
		if row.kind == "file" && row.name == "keep.txt" {
			files++
		}
	}
	if files != 1 {
		t.Fatalf("page files must be untouched: %+v", rows)
	}
}

// Keys that start with the delimiter (uploads that doubled the slash)
// collapse into a slash-named pseudo folder; the listing must surface it,
// the level must be enterable, and MCP keys must stay exact.
func TestLeadingSlashKeys(t *testing.T) {
	fake, client := newFilesystemClient(t)
	fake.put("bucket-a", "/zhiyi-iipmes/pic.jpg", "x", "image/jpeg")
	fake.put("bucket-a", "/top.jpg", "x", "image/jpeg")
	fake.put("bucket-a", "docs/a.txt", "hello world", "text/plain")

	result, pluginError := fsCall(t, client, "qiniu/list", map[string]any{"bucket": "bucket-a", "prefix": "", "limit": 10})
	if pluginError != nil {
		t.Fatalf("root listing: %s", pluginError.Message)
	}
	slash := 0
	var slashRow fsRow
	for _, row := range fsRows(t, result) {
		if row.kind == "directory" && row.name == "/" {
			slash++
			slashRow = row
		}
	}
	if slash != 1 || slashRow.uri != "qiniu://bucket-a//" {
		t.Fatalf("pseudo folder rows: %d %+v", slash, slashRow)
	}

	level, pluginError := fsCall(t, client, "qiniu/list", map[string]any{"bucket": "bucket-a", "prefix": "/", "limit": 10})
	if pluginError != nil {
		t.Fatalf("pseudo level: %s", pluginError.Message)
	}
	rows := fsRows(t, level)
	// "/zhiyi-iipmes/pic.jpg" nests under a folder inside the pseudo
	// level; "/top.jpg" sits directly at the top.
	if len(rows) != 2 ||
		rows[0] != (fsRow{name: "zhiyi-iipmes", uri: "qiniu://bucket-a//zhiyi-iipmes/", kind: "directory"}) ||
		rows[1] != (fsRow{name: "top.jpg", uri: "qiniu://bucket-a//top.jpg", kind: "file"}) {
		t.Fatalf("pseudo level page: %+v", rows)
	}

	// The host filesystem protocol shows the same folder.
	protocol, pluginError := fsCall(t, client, "filesystem/list", map[string]any{"uri": "qiniu://bucket-a/", "limit": 10})
	if pluginError != nil {
		t.Fatalf("protocol listing: %s", pluginError.Message)
	}
	slash = 0
	for _, row := range fsRows(t, protocol) {
		if row.kind == "directory" && row.name == "/" {
			slash++
		}
	}
	if slash != 1 {
		t.Fatalf("protocol pseudo folder: %d", slash)
	}

	// MCP stat addresses leading-slash keys exactly.
	text, failed := callTool(t, client, "stat_objects", map[string]any{"bucket": "bucket-a", "keys": []any{"/zhiyi-iipmes/pic.jpg"}})
	mustSucceed(t, "stat leading slash", text, failed)
	if !strings.Contains(text, "pic.jpg") || strings.Contains(text, "612") {
		t.Errorf("leading-slash key must be addressable: %s", text)
	}
}
