package main

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	dbxpluginsdk "github.com/t8y2/dbx/plugins/sdk/go/dbx-plugin-sdk"
)

func newTransferClient(t *testing.T) (*fakeQiniu, *qiniuClient, *plugin) {
	t.Helper()
	fake, client := newFilesystemClient(t)
	p := &plugin{clients: map[string]*qiniuClient{"c1": client}}
	p.initTransfers()
	return fake, client, p
}

func mustRPC(t *testing.T, p *plugin, method string, params map[string]any) map[string]any {
	t.Helper()
	result, pluginError := p.rpc(t, method, params)
	if pluginError != nil {
		t.Fatalf("%s: %s", method, pluginError.Message)
	}
	return result
}

func failRPC(t *testing.T, p *plugin, method string, params map[string]any) *dbxpluginsdk.PluginError {
	t.Helper()
	_, pluginError := p.rpc(t, method, params)
	if pluginError == nil {
		t.Fatalf("%s unexpectedly succeeded", method)
	}
	return pluginError
}

// rpc sends a workbench request to this plugin instance, so transfer
// sessions survive from one call to the next, and round-trips the result
// through JSON the way the host bridge does.
func (p *plugin) rpc(t *testing.T, method string, params map[string]any) (map[string]any, *dbxpluginsdk.PluginError) {
	t.Helper()
	params["connectionId"] = "c1"
	payload, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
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

func TestUploadStream(t *testing.T) {
	fake, _, p := newTransferClient(t)
	content := strings.Repeat("0123456789abcdef", 8) // 128 bytes, split into odd chunks
	opened := mustRPC(t, p, "qiniu/upload/open", map[string]any{
		"bucket": "bucket-a", "key": "upload/report.txt", "size": len(content), "contentType": "text/plain",
	})
	uploadID, _ := opened["uploadId"].(string)
	if uploadID == "" || opened["chunkBytes"] != float64(suggestedUploadChunk) {
		t.Fatalf("open result: %+v", opened)
	}
	for offset := 0; offset < len(content); offset += 48 {
		end := min(offset+48, len(content))
		chunk := content[offset:end]
		result := mustRPC(t, p, "qiniu/upload/write", map[string]any{"uploadId": uploadID, "dataBase64": base64.StdEncoding.EncodeToString([]byte(chunk))})
		if result["received"] != float64(end) {
			t.Fatalf("received after chunk: %v, want %d", result["received"], end)
		}
	}
	finished := mustRPC(t, p, "qiniu/upload/finish", map[string]any{"uploadId": uploadID})
	if finished["key"] != "upload/report.txt" || finished["size"] != float64(len(content)) || finished["hash"] != "Uh" {
		t.Errorf("finish result: %+v", finished)
	}
	stored := fake.object("bucket-a", "upload/report.txt")
	if stored == nil || string(stored.data) != content || stored.contentType != "text/plain" {
		t.Errorf("streamed upload stored wrong content: %+v", stored)
	}
	if p.uploadSession(uploadID) != nil {
		t.Error("finished upload must be removed")
	}
	if _, pluginError := p.rpc(t, "qiniu/upload/write", map[string]any{"uploadId": uploadID, "dataBase64": "YQ=="}); pluginError == nil {
		t.Error("writing to a finished upload must fail")
	}
}

func TestUploadGuards(t *testing.T) {
	fake, _, p := newTransferClient(t)

	if _, pluginError := p.rpc(t, "qiniu/upload/open", map[string]any{"bucket": "bucket-a", "key": "x", "size": -1}); pluginError == nil {
		t.Error("negative size accepted")
	}
	if _, pluginError := p.rpc(t, "qiniu/upload/open", map[string]any{"bucket": "bucket-a", "key": "x", "size": maxFileUploadBytes + 1}); pluginError == nil {
		t.Error("oversized upload accepted")
	}
	if _, pluginError := p.rpc(t, "qiniu/upload/open", map[string]any{"bucket": "bucket-a", "key": "x", "size": 1, "contentType": "bad\r\nx"}); pluginError == nil {
		t.Error("invalid content type accepted")
	}
	readOnly := newTestClient(t, fake, connectionConfig{readOnly: true, domain: fake.host()})
	readOnlyPlugin := &plugin{clients: map[string]*qiniuClient{"c1": readOnly}}
	if pluginError := failRPC(t, readOnlyPlugin, "qiniu/upload/open", map[string]any{"bucket": "bucket-a", "key": "x", "size": 1}); !strings.Contains(pluginError.Message, "read-only") {
		t.Errorf("read-only connection must refuse uploads: %v", pluginError)
	}

	// More data than declared tears the session down.
	opened := mustRPC(t, p, "qiniu/upload/open", map[string]any{"bucket": "bucket-a", "key": "overflow.bin", "size": 4})
	uploadID, _ := opened["uploadId"].(string)
	if _, pluginError := p.rpc(t, "qiniu/upload/write", map[string]any{"uploadId": uploadID, "dataBase64": base64.StdEncoding.EncodeToString([]byte("12345"))}); pluginError == nil || !strings.Contains(pluginError.Message, "declared size") {
		t.Errorf("overflow must be rejected: %v", pluginError)
	}
	if p.uploadSession(uploadID) != nil || fake.object("bucket-a", "overflow.bin") != nil {
		t.Error("overflowed upload must be discarded")
	}

	// Finishing with too few bytes fails without storing anything.
	opened = mustRPC(t, p, "qiniu/upload/open", map[string]any{"bucket": "bucket-a", "key": "short.bin", "size": 10})
	uploadID, _ = opened["uploadId"].(string)
	mustRPC(t, p, "qiniu/upload/write", map[string]any{"uploadId": uploadID, "dataBase64": "MTIz"})
	if _, pluginError := p.rpc(t, "qiniu/upload/finish", map[string]any{"uploadId": uploadID}); pluginError == nil || !strings.Contains(pluginError.Message, "incomplete") {
		t.Errorf("incomplete upload must fail: %v", pluginError)
	}
	if fake.object("bucket-a", "short.bin") != nil {
		t.Error("incomplete upload must not be stored")
	}

	// Aborting mid-stream cancels the server-side upload.
	opened = mustRPC(t, p, "qiniu/upload/open", map[string]any{"bucket": "bucket-a", "key": "aborted.bin", "size": 20})
	uploadID, _ = opened["uploadId"].(string)
	mustRPC(t, p, "qiniu/upload/write", map[string]any{"uploadId": uploadID, "dataBase64": "MTIz"})
	mustRPC(t, p, "qiniu/upload/abort", map[string]any{"uploadId": uploadID})
	if p.uploadSession(uploadID) != nil {
		t.Error("aborted upload must be removed")
	}
	if _, pluginError := p.rpc(t, "qiniu/upload/write", map[string]any{"uploadId": uploadID, "dataBase64": "MTIz"}); pluginError == nil {
		t.Error("writing to an aborted upload must fail")
	}
	mustRPC(t, p, "qiniu/upload/abort", map[string]any{"uploadId": "missing"})

	// The concurrency cap holds.
	ids := []string{}
	for index := 0; index < maxConcurrentUploads; index++ {
		opened = mustRPC(t, p, "qiniu/upload/open", map[string]any{"bucket": "bucket-a", "key": "cap/" + strings.Repeat("a", index+1), "size": 100})
		ids = append(ids, opened["uploadId"].(string))
	}
	if _, pluginError := p.rpc(t, "qiniu/upload/open", map[string]any{"bucket": "bucket-a", "key": "cap/overflow", "size": 100}); pluginError == nil || !strings.Contains(pluginError.Message, "at most") {
		t.Errorf("concurrency cap not enforced: %v", pluginError)
	}
	for _, id := range ids {
		mustRPC(t, p, "qiniu/upload/abort", map[string]any{"uploadId": id})
	}
	if _, pluginError := p.rpc(t, "qiniu/upload/finish", map[string]any{"uploadId": "ghost"}); pluginError == nil {
		t.Error("unknown upload id accepted")
	}
}

func TestDownloadStream(t *testing.T) {
	_, _, p := newTransferClient(t)
	opened := mustRPC(t, p, "qiniu/download/open", map[string]any{"bucket": "bucket-a", "key": "docs/a.txt"})
	downloadID, _ := opened["downloadId"].(string)
	if downloadID == "" || opened["size"] != float64(11) || opened["contentType"] != "text/plain" || opened["etag"] != "H11" {
		t.Fatalf("open result: %+v", opened)
	}
	first := mustRPC(t, p, "qiniu/download/read", map[string]any{"downloadId": downloadID, "length": 5})
	decoded, _ := base64.StdEncoding.DecodeString(first["dataBase64"].(string))
	if string(decoded) != "hello" || first["eof"] != false || first["length"] != float64(5) {
		t.Fatalf("first chunk: %+v", first)
	}
	second := mustRPC(t, p, "qiniu/download/read", map[string]any{"downloadId": downloadID, "length": 4096})
	decoded, _ = base64.StdEncoding.DecodeString(second["dataBase64"].(string))
	if string(decoded) != " world" || second["eof"] != true {
		t.Fatalf("last chunk: %+v", second)
	}
	if p.downloadSession(downloadID) != nil {
		t.Error("finished download must be removed")
	}
	if _, pluginError := p.rpc(t, "qiniu/download/read", map[string]any{"downloadId": downloadID}); pluginError == nil {
		t.Error("reading a finished download must fail")
	}
	mustRPC(t, p, "qiniu/download/close", map[string]any{"downloadId": downloadID})

	if _, pluginError := p.rpc(t, "qiniu/download/open", map[string]any{"bucket": "bucket-a", "key": "docs/missing.txt"}); pluginError == nil || !strings.Contains(pluginError.Message, "not found") {
		t.Errorf("missing object must fail: %v", pluginError)
	}
	if _, pluginError := p.rpc(t, "qiniu/download/read", map[string]any{"downloadId": "ghost"}); pluginError == nil {
		t.Error("unknown download id accepted")
	}
	if _, pluginError := p.rpc(t, "qiniu/download/read", map[string]any{"downloadId": "ghost", "length": maxTransferChunkBytes + 1}); pluginError == nil || !strings.Contains(pluginError.Message, "length must be between") {
		t.Errorf("oversized read length accepted: %v", pluginError)
	}
}

func TestTransferLifecycle(t *testing.T) {
	fake, _, p := newTransferClient(t)
	opened := mustRPC(t, p, "qiniu/upload/open", map[string]any{"bucket": "bucket-a", "key": "idle.bin", "size": 10})
	uploadID := opened["uploadId"].(string)
	download := mustRPC(t, p, "qiniu/download/open", map[string]any{"bucket": "bucket-a", "key": "docs/b.bin"})
	downloadID := download["downloadId"].(string)

	// Idle sessions are reaped once they stop making progress.
	p.reapIdleTransfers(time.Now().Add(uploadIdleTimeout + time.Minute))
	if p.uploadSession(uploadID) != nil {
		t.Error("idle upload was not reaped")
	}
	if p.downloadSession(downloadID) == nil {
		t.Error("download reaped before its own idle timeout")
	}
	p.reapIdleTransfers(time.Now().Add(downloadIdleTimeout + time.Minute))
	if p.downloadSession(downloadID) != nil {
		t.Error("idle download was not reaped")
	}

	// Disconnecting tears down the connection's transfers right away.
	opened = mustRPC(t, p, "qiniu/upload/open", map[string]any{"bucket": "bucket-a", "key": "live.bin", "size": 10})
	uploadID = opened["uploadId"].(string)
	if _, pluginError := p.disconnect(map[string]any{"connection": map[string]any{
		"id": "c1", "username": "AK", "password": "SK", "external_config": map[string]any{"bucket": "bucket-a", "region": "z0"},
	}}); pluginError != nil {
		t.Fatalf("disconnect: %s", pluginError.Message)
	}
	if p.uploadSession(uploadID) != nil || p.connectedClient("c1") != nil {
		t.Error("disconnect must drop the connection and its transfers")
	}
	if _, pluginError := p.rpc(t, "qiniu/upload/open", map[string]any{"bucket": "bucket-a", "key": "x", "size": 1}); pluginError == nil || !strings.Contains(pluginError.Message, "not open") {
		t.Errorf("transfers must require an open connection: %v", pluginError)
	}
	if fake.object("bucket-a", "live.bin") != nil {
		t.Error("torn-down upload must not complete")
	}
}

func TestUILinkAndBuckets(t *testing.T) {
	fake, client := newFilesystemClient(t)
	p := &plugin{clients: map[string]*qiniuClient{"c1": client}}
	p.initTransfers()
	_ = fake

	buckets := mustRPC(t, p, "qiniu/buckets", map[string]any{})
	list, _ := buckets["buckets"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["name"] != "bucket-a" || list[0].(map[string]any)["default"] != true {
		t.Errorf("bucket list: %+v", buckets)
	}

	link := mustRPC(t, p, "qiniu/link", map[string]any{"key": "docs/a.txt", "expires_secs": 600})
	if link["url"] != "https://"+fake.host()+"/docs/a.txt" || link["private"] != false {
		t.Errorf("public link: %+v", link)
	}
	// Without a connection domain the first bound bucket domain is used.
	plain := newTestClient(t, fake, connectionConfig{domain: ""})
	plainPlugin := &plugin{clients: map[string]*qiniuClient{"c1": plain}}
	link = mustRPC(t, plainPlugin, "qiniu/link", map[string]any{"key": "docs/a.txt"})
	if link["url"] != "https://cdn.example.com/docs/a.txt" {
		t.Errorf("bound domain link: %+v", link)
	}
	fake.mu.Lock()
	fake.private["bucket-a"] = true
	fake.mu.Unlock()
	privateClient := newTestClient(t, fake, connectionConfig{domain: "cdn.example.com"})
	privatePlugin := &plugin{clients: map[string]*qiniuClient{"c1": privateClient}}
	link = mustRPC(t, privatePlugin, "qiniu/link", map[string]any{"key": "docs/a.txt"})
	if link["private"] != true || !strings.Contains(link["url"].(string), "?e=") || !strings.Contains(link["url"].(string), "&token=AK:") {
		t.Errorf("private link must be signed: %+v", link)
	}
	if pluginError := failRPC(t, p, "qiniu/link", map[string]any{"key": "docs/a.txt", "expires_secs": 5}); !strings.Contains(pluginError.Message, "expires_secs") {
		t.Errorf("expiry bounds: %v", pluginError)
	}

	// Domains are bucket-scoped: the connection domain serves its default
	// bucket only; other buckets fall back to their bound domains, and an
	// explicit domain still wins.
	fake.put("bucket-b", "x.txt", "x", "text/plain")
	connPlugin := &plugin{clients: map[string]*qiniuClient{"c1": newTestClient(t, fake, connectionConfig{domain: "conn.example.com"})}}
	link = mustRPC(t, connPlugin, "qiniu/link", map[string]any{"key": "docs/a.txt"})
	if !strings.HasPrefix(link["url"].(string), "https://conn.example.com/docs/a.txt") {
		t.Errorf("default bucket must use the connection domain: %+v", link)
	}
	link = mustRPC(t, connPlugin, "qiniu/link", map[string]any{"bucket": "bucket-b", "key": "x.txt"})
	if link["url"] != "https://bound-b.example.com/x.txt" {
		t.Errorf("other buckets must use their bound domain, got %+v", link)
	}
	link = mustRPC(t, connPlugin, "qiniu/link", map[string]any{"bucket": "bucket-b", "key": "x.txt", "domain": "other.example.com"})
	if link["url"] != "https://other.example.com/x.txt" {
		t.Errorf("explicit domain must win: %+v", link)
	}

	// The hand-configured map beats every automatic resolution.
	mappedPlugin := &plugin{clients: map[string]*qiniuClient{"c1": newTestClient(t, fake, connectionConfig{
		domain: "conn.example.com", domainMap: map[string]string{"bucket-a": "mapped.example.com", "bucket-b": "mapped-b.example.com"},
	})}}
	link = mustRPC(t, mappedPlugin, "qiniu/link", map[string]any{"key": "docs/a.txt"})
	if !strings.HasPrefix(link["url"].(string), "https://mapped.example.com/docs/a.txt") {
		t.Errorf("the domain map must win for the mapped bucket: %+v", link)
	}
	link = mustRPC(t, mappedPlugin, "qiniu/link", map[string]any{"bucket": "bucket-b", "key": "x.txt"})
	if !strings.HasPrefix(link["url"].(string), "https://mapped-b.example.com/x.txt") {
		t.Errorf("the domain map must win for another bucket: %+v", link)
	}
	buckets = mustRPC(t, mappedPlugin, "qiniu/buckets", map[string]any{})
	if buckets["domainMap"].(map[string]any)["bucket-a"] != "mapped.example.com" {
		t.Errorf("bucket list should carry the domain map: %+v", buckets["domainMap"])
	}
	buckets = mustRPC(t, connPlugin, "qiniu/buckets", map[string]any{})
	list, _ = buckets["buckets"].([]any)
	for _, entry := range list {
		item := entry.(map[string]any)
		if item["name"] == "bucket-a" && len(item["domains"].([]any)) == 0 {
			t.Errorf("bucket list should carry bound domains: %+v", item)
		}
	}
}
