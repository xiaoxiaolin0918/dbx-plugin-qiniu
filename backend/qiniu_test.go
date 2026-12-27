package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/qiniu/go-sdk/v7/cdn"
	clientv1 "github.com/qiniu/go-sdk/v7/client"
	"github.com/qiniu/go-sdk/v7/storage"

	dbxpluginsdk "github.com/t8y2/dbx/plugins/sdk/go/dbx-plugin-sdk"
)

// ---- catalog / manifest consistency ----

func TestCatalogMatchesManifest(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "manifest.json"))
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	var manifest struct {
		Contributions []struct {
			Type     string `json:"type"`
			Toolsets []struct {
				ID string `json:"id"`
			} `json:"toolsets"`
			Tools map[string]struct {
				Toolset string `json:"toolset"`
				Access  string `json:"access"`
			} `json:"tools"`
		} `json:"contributions"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatalf("parse manifest: %v", err)
	}
	var mcp *struct {
		Type     string `json:"type"`
		Toolsets []struct {
			ID string `json:"id"`
		} `json:"toolsets"`
		Tools map[string]struct {
			Toolset string `json:"toolset"`
			Access  string `json:"access"`
		} `json:"tools"`
	}
	for index := range manifest.Contributions {
		if manifest.Contributions[index].Type == "mcp" {
			mcp = &manifest.Contributions[index]
		}
	}
	if mcp == nil {
		t.Fatal("manifest declares no mcp contribution")
	}
	toolsets := map[string]bool{}
	for _, toolset := range mcp.Toolsets {
		toolsets[toolset.ID] = true
	}

	catalog := toolCatalog()
	handlers := toolHandlers()
	seen := map[string]bool{}
	for _, meta := range catalog {
		declaration, ok := mcp.Tools[meta.name]
		if !ok {
			t.Errorf("tool %s is implemented but not declared in manifest mcp.tools", meta.name)
			continue
		}
		if declaration.Toolset != meta.toolset || declaration.Access != meta.access {
			t.Errorf("tool %s: manifest says toolset=%s access=%s, code says toolset=%s access=%s",
				meta.name, declaration.Toolset, declaration.Access, meta.toolset, meta.access)
		}
		if !toolsets[meta.toolset] {
			t.Errorf("tool %s references undeclared toolset %s", meta.name, meta.toolset)
		}
		if meta.access != accessRead && meta.access != accessWrite && meta.access != accessFull {
			t.Errorf("tool %s has invalid access %q", meta.name, meta.access)
		}
		properties, _ := meta.schema["properties"].(map[string]any)
		if _, ok := properties["connectionId"]; !ok {
			t.Errorf("tool %s does not declare the host-bound connectionId property", meta.name)
		}
		if meta.schema["type"] != "object" {
			t.Errorf("tool %s schema is not an object", meta.name)
		}
		if handlers[meta.name] == nil {
			t.Errorf("tool %s has no handler", meta.name)
		}
		seen[meta.name] = true
	}
	for name := range mcp.Tools {
		if !seen[name] {
			t.Errorf("manifest declares tool %s but the sidecar does not implement it", name)
		}
	}
	if len(catalog) != 14 {
		t.Errorf("expected 14 tools, found %d", len(catalog))
	}
}

func TestMCPShape(t *testing.T) {
	result := mcpToolsResult()
	tools, ok := result["tools"].([]any)
	if !ok || len(tools) != 14 {
		t.Fatalf("unexpected tools payload: %#v", result)
	}
	first, _ := tools[0].(map[string]any)
	if first["name"] != "list_objects" {
		t.Fatalf("unexpected first tool %#v", first)
	}
	annotations, _ := first["annotations"].(map[string]any)
	if annotations["readOnlyHint"] != true {
		t.Fatalf("read tool must carry readOnlyHint: %#v", annotations)
	}
	deleteIndex := -1
	for index, entry := range tools {
		if entry.(map[string]any)["name"] == "delete_objects" {
			deleteIndex = index
		}
	}
	deleteAnnotations, _ := tools[deleteIndex].(map[string]any)["annotations"].(map[string]any)
	if deleteAnnotations["destructiveHint"] != true || deleteAnnotations["readOnlyHint"] != false {
		t.Fatalf("delete tool must be destructive and writable: %#v", deleteAnnotations)
	}
}

// ---- connection payload parsing ----

func TestParseConnectionConfig(t *testing.T) {
	base := func() map[string]any {
		return map[string]any{
			"connection": map[string]any{
				"id":        "c1",
				"username":  "AK-EXAMPLE",
				"read_only": true,
				"external_config": map[string]any{
					"bucket":               "My-Bucket",
					"region":               "Z1",
					"domain":               "https://CDN.Example.com/path",
					"connect_timeout_secs": json.Number("5"),
				},
				"connection_secrets": map[string]any{"secret_key": "SK-EXAMPLE"},
			},
		}
	}
	configuration, pluginError := parseConnectionConfig(base())
	if pluginError != nil {
		t.Fatalf("unexpected error: %s", pluginError.Message)
	}
	if configuration.accessKey != "AK-EXAMPLE" || configuration.secretKey != "SK-EXAMPLE" {
		t.Errorf("credentials not read: %+v", configuration)
	}
	if configuration.bucket != "my-bucket" || configuration.regionID != "z1" || configuration.domain != "cdn.example.com" {
		t.Errorf("config not normalized: %+v", configuration)
	}
	if configuration.timeout != 5*time.Second || !configuration.readOnly {
		t.Errorf("timeout/readOnly not applied: %+v", configuration)
	}

	passwordFallback := base()
	delete(passwordFallback["connection"].(map[string]any), "connection_secrets")
	passwordFallback["connection"].(map[string]any)["password"] = "SK-FALLBACK"
	if configuration, pluginError = parseConnectionConfig(passwordFallback); pluginError != nil || configuration.secretKey != "SK-FALLBACK" {
		t.Errorf("password fallback failed: %+v %v", configuration, pluginError)
	}

	cases := []struct {
		name   string
		mutate func(connection map[string]any)
	}{
		{"missing access key", func(c map[string]any) { delete(c, "username") }},
		{"missing secret key", func(c map[string]any) { delete(c, "connection_secrets"); delete(c, "password") }},
		{"bad bucket", func(c map[string]any) { c["external_config"].(map[string]any)["bucket"] = "a" }},
		{"bad region", func(c map[string]any) { c["external_config"].(map[string]any)["region"] = "mars" }},
		{"bad domain", func(c map[string]any) { c["external_config"].(map[string]any)["domain"] = "not a host" }},
	}
	for _, testCase := range cases {
		values := base()
		testCase.mutate(values["connection"].(map[string]any))
		if _, pluginError := parseConnectionConfig(values); pluginError == nil {
			t.Errorf("%s: expected an error", testCase.name)
		}
	}

	defaults := map[string]any{"connection": map[string]any{"id": "c2", "username": "ak", "password": "sk"}}
	configuration, pluginError = parseConnectionConfig(defaults)
	if pluginError != nil {
		t.Fatalf("minimal payload rejected: %s", pluginError.Message)
	}
	if configuration.regionID != "auto" || configuration.bucket != "" || configuration.domain != "" || configuration.timeout != defaultRequestTimeout {
		t.Errorf("defaults not applied: %+v", configuration)
	}
}

func TestNormalizeKey(t *testing.T) {
	if key, err := normalizeKey("  /docs/a.txt "); err != nil || key != "docs/a.txt" {
		t.Fatalf("normalizeKey: %q %v", key, err)
	}
	if _, err := normalizeKey("/"); err == nil {
		t.Fatal("empty key accepted")
	}
	if _, err := normalizeKey("bad\x01key"); err == nil {
		t.Fatal("control character accepted")
	}
	if _, err := normalizeKey(strings.Repeat("k", maxKeyBytes+1)); err == nil {
		t.Fatal("oversized key accepted")
	}
}

// ---- link signing ----

func TestPrivateURLSigning(t *testing.T) {
	client := newQiniuClient(connectionConfig{accessKey: "AK", secretKey: "SK", regionID: "z0", timeout: time.Second})
	link := client.privateURL("cdn.example.com", "docs/a b.png", "imageMogr2/thumbnail/200x", 1700000000)
	signed := "https://cdn.example.com/docs/a%20b.png?imageMogr2/thumbnail/200x&e=1700000000"
	mac := hmac.New(sha1.New, []byte("SK"))
	mac.Write([]byte(signed))
	expected := signed + "&token=AK:" + base64.URLEncoding.EncodeToString(mac.Sum(nil))
	if link != expected {
		t.Fatalf("private URL mismatch\n got: %s\nwant: %s", link, expected)
	}
	plain := client.privateURL("cdn.example.com", "k.txt", "", 1700000000)
	if !strings.HasPrefix(plain, "https://cdn.example.com/k.txt?e=1700000000&token=AK:") {
		t.Fatalf("unexpected private URL without query: %s", plain)
	}
	public := publicURL("cdn.example.com", "a/b?c d.txt", "x=1")
	if public != "https://cdn.example.com/a/b%3Fc%20d.txt?x=1" {
		t.Fatalf("unexpected public URL: %s", public)
	}
}

// ---- fake Qiniu API ----

type recordedRequest struct {
	method        string
	host          string
	path          string
	query         url.Values
	authorization string
	body          []byte
	form          url.Values
}

type fakeQiniu struct {
	server        *httptest.Server
	mu            sync.Mutex
	requests      []recordedRequest
	unknown       []string
	bucketPrivate int
	listItems     []map[string]any
	listMarker    string
	uploadToken   string
}

func newFakeQiniu(t *testing.T) *fakeQiniu {
	fake := &fakeQiniu{listItems: []map[string]any{
		{"key": "docs/a.txt", "putTime": 17000000000000000, "hash": "Ha", "fsize": 12, "mimeType": "text/plain", "type": 0, "status": 0, "md5": "ma"},
		{"key": "docs/b.bin", "putTime": 17000001000000000, "hash": "Hb", "fsize": 2048, "mimeType": "application/octet-stream", "type": 1, "status": 1},
	}}
	fake.server = httptest.NewServer(http.HandlerFunc(fake.handle))
	t.Cleanup(fake.server.Close)
	return fake
}

func (f *fakeQiniu) host() string {
	parsed, _ := url.Parse(f.server.URL)
	return parsed.Host
}

func (f *fakeQiniu) httpClient() *http.Client {
	return &http.Client{Transport: rewriteTransport{target: f.server.URL}}
}

// rewriteTransport sends every request to the fake server while preserving
// the original Host header, so SDK requests for rs/rsf/uc hosts land here.
type rewriteTransport struct {
	target string
}

func (r rewriteTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	target, _ := url.Parse(r.target)
	clone := request.Clone(request.Context())
	clone.URL.Scheme = target.Scheme
	clone.URL.Host = target.Host
	return http.DefaultTransport.RoundTrip(clone)
}

func (f *fakeQiniu) handle(w http.ResponseWriter, r *http.Request) {
	record := recordedRequest{method: r.Method, host: r.Host, path: r.URL.Path, query: r.URL.Query(), authorization: r.Header.Get("Authorization")}
	// Form bodies must be parsed before anything reads the stream; only
	// non-form payloads (JSON) are kept raw.
	switch contentType := r.Header.Get("Content-Type"); {
	case strings.HasPrefix(contentType, "multipart/form-data"):
		if err := r.ParseMultipartForm(32 << 20); err == nil {
			record.form = r.MultipartForm.Value
			if files := r.MultipartForm.File["file"]; len(files) > 0 {
				if file, err := files[0].Open(); err == nil {
					record.body, _ = io.ReadAll(io.LimitReader(file, 8<<20))
					file.Close()
				}
			}
		}
	case strings.HasPrefix(contentType, "application/x-www-form-urlencoded"):
		if err := r.ParseForm(); err == nil {
			record.form = r.PostForm
		}
	default:
		record.body, _ = io.ReadAll(io.LimitReader(r.Body, 8<<20))
	}
	f.mu.Lock()
	f.requests = append(f.requests, record)
	f.mu.Unlock()

	// The SDK's anti-hijacking interceptor rejects responses without a
	// request id header, so every fake answer carries one.
	w.Header().Set("X-Reqid", "fake-reqid")
	writeJSON := func(status int, payload any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(payload)
	}
	path := r.URL.Path
	// /list is a form POST in the SDK; other endpoints use the URL query.
	parameters := r.URL.Query()
	if path == "/list" {
		_ = r.ParseForm()
		parameters = r.Form
	}
	switch {
	case path == "/v2/tune/refresh":
		writeJSON(http.StatusOK, map[string]any{"code": 200, "requestId": "req-refresh", "urlQuotaDay": 100, "urlSurplusDay": 99, "dirQuotaDay": 10, "dirSurplusDay": 10})
	case path == "/v2/tune/prefetch":
		writeJSON(http.StatusOK, map[string]any{"code": 200, "requestId": "req-prefetch", "quotaDay": 10, "surplusDay": 9})
	case path == "/buckets":
		writeJSON(http.StatusOK, []string{"bucket-b", "bucket-a"})
	case strings.HasPrefix(path, "/v2/bucketInfo"):
		writeJSON(http.StatusOK, map[string]any{"private": f.bucketPrivate, "protected": 0, "max_age": 86400, "ctime": "2025-01-01T00:00:00+08:00", "region": "z0"})
	case strings.HasPrefix(path, "/getbucketquota"):
		writeJSON(http.StatusOK, map[string]any{"size": 1073741824, "count": 100})
	case strings.Contains(path, "domain"):
		writeJSON(http.StatusOK, []map[string]any{{"domain": "cdn.example.com", "tbl": "bucket-a"}, {"domain": "cdn2.example.com", "tbl": "bucket-a"}})
	case path == "/v4/query" || path == "/v2/query":
		writeJSON(http.StatusOK, map[string]any{"hosts": []map[string]any{{"region": "z0", "up": map[string]any{"domains": []string{"up.qiniup.com"}}, "io": map[string]any{"domains": []string{"iovip.qiniuio.com"}}, "rs": map[string]any{"domains": []string{"rs-z0.qiniuapi.com"}}, "rsf": map[string]any{"domains": []string{"rsf-z0.qiniuapi.com"}}}}, "ttl": 86400})
	case path == "/list":
		items := f.listItems
		if parameters.Get("marker") == "m2" {
			items = []map[string]any{{"key": "docs/c.txt", "putTime": 17000002000000000, "hash": "Hc", "fsize": 3, "mimeType": "text/plain"}}
		}
		writeJSON(http.StatusOK, map[string]any{"items": items, "marker": f.listMarker})
	case path == "/batch":
		_ = r.ParseForm()
		operations := r.PostForm["op"]
		responses := make([]map[string]any, 0, len(operations))
		for _, operation := range operations {
			responses = append(responses, f.batchResponse(operation))
		}
		writeJSON(http.StatusOK, responses)
	case strings.HasPrefix(path, "/copy/") || strings.HasPrefix(path, "/move/"):
		if strings.HasSuffix(path, "/force/0") {
			writeJSON(http.StatusOK, map[string]any{})
		} else {
			writeJSON(http.StatusOK, map[string]any{})
		}
	case strings.HasPrefix(path, "/fetch/"):
		writeJSON(http.StatusOK, map[string]any{"hash": "Fh", "fsize": 11, "mimeType": "text/plain", "key": "fetched.txt"})
	case r.Method == http.MethodPost && path == "/":
		f.mu.Lock()
		f.uploadToken = record.form.Get("token")
		f.mu.Unlock()
		writeJSON(http.StatusOK, map[string]any{"key": record.form.Get("key"), "hash": "Uh", "fsize": "5", "mimeType": "text/plain"})
	case r.Method == http.MethodGet && path == "/docs/a.txt":
		if f.bucketPrivate == 1 {
			if parameters.Get("token") == "" || parameters.Get("e") == "" {
				writeJSON(http.StatusUnauthorized, map[string]any{"error": "token required"})
				return
			}
		}
		if r.Header.Get("Range") != "" {
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Content-Length", "5")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("hello"))
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("hello world"))
	default:
		f.mu.Lock()
		f.unknown = append(f.unknown, r.Method+" "+r.Host+path)
		f.mu.Unlock()
		writeJSON(http.StatusNotFound, map[string]any{"error": "unknown fake endpoint"})
	}
}

// batchResponse answers one /batch operation; the encoded entry reveals
// which key the op refers to so missing keys can answer 612.
func (f *fakeQiniu) batchResponse(operation string) map[string]any {
	parts := strings.Split(strings.TrimPrefix(operation, "/"), "/")
	key := ""
	if len(parts) >= 2 {
		if decoded, err := base64.URLEncoding.DecodeString(parts[1]); err == nil {
			if _, parsed, found := strings.Cut(string(decoded), ":"); found {
				key = parsed
			}
		}
	}
	if strings.Contains(key, "missing") {
		return map[string]any{"code": 612, "data": map[string]any{"error": "no such file or directory"}}
	}
	if parts[0] == "delete" {
		return map[string]any{"code": 200}
	}
	return map[string]any{"code": 200, "data": map[string]any{"fsize": 12, "hash": "Ha", "mimeType": "text/plain", "putTime": 17000000000000000, "md5": "ma", "type": 0, "status": 0}}
}

func (f *fakeQiniu) recorded(t *testing.T, method, pathOrPrefix string) recordedRequest {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for index := len(f.requests) - 1; index >= 0; index-- {
		record := f.requests[index]
		if record.method == method && (record.path == pathOrPrefix || strings.HasPrefix(record.path, pathOrPrefix)) {
			return record
		}
	}
	t.Fatalf("no %s %s request recorded; got %+v", method, pathOrPrefix, f.requests)
	return recordedRequest{}
}

func (f *fakeQiniu) assertNoUnknown(t *testing.T) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.unknown) > 0 {
		t.Fatalf("fake server received unexpected requests: %v", f.unknown)
	}
}

func newTestClient(t *testing.T, fake *fakeQiniu, configuration connectionConfig) *qiniuClient {
	t.Helper()
	configuration.accessKey = "AK"
	configuration.secretKey = "SK"
	if configuration.regionID == "" {
		configuration.regionID = "z0"
	}
	if configuration.timeout == 0 {
		configuration.timeout = 5 * time.Second
	}
	if configuration.bucket == "" {
		configuration.bucket = "bucket-a"
	}
	client := newQiniuClient(configuration)
	client.httpClient = fake.httpClient()
	client.bm = storage.NewBucketManagerEx(client.mac, client.storageCfg, &clientv1.Client{Client: fake.httpClient()})
	client.uploader = storage.NewFormUploaderEx(client.storageCfg, &clientv1.Client{Client: fake.httpClient()})
	return client
}

// callTool runs one MCP tool against the single registered connection and
// returns the text payload plus the isError flag.
func callTool(t *testing.T, client *qiniuClient, name string, arguments map[string]any) (string, bool) {
	t.Helper()
	p := &plugin{clients: map[string]*qiniuClient{"c1": client}}
	result, pluginError := p.callMCPTool(map[string]any{"tool": name, "arguments": arguments})
	if pluginError != nil {
		t.Fatalf("%s: plugin error %s", name, pluginError.Message)
	}
	payload, _ := result.(map[string]any)
	content, _ := payload["content"].([]any)
	text, _ := content[0].(map[string]any)["text"].(string)
	failed, _ := payload["isError"].(bool)
	return text, failed
}

func mustSucceed(t *testing.T, name, text string, failed bool) {
	t.Helper()
	if failed {
		t.Fatalf("%s failed: %s", name, text)
	}
}

func mustFail(t *testing.T, name, text string, failed bool) string {
	t.Helper()
	if !failed {
		t.Fatalf("%s unexpectedly succeeded: %s", name, text)
	}
	return text
}

func decodeUploadPolicy(t *testing.T, token string) map[string]any {
	t.Helper()
	for _, part := range strings.Split(token, ":") {
		if decoded, err := base64.URLEncoding.DecodeString(part); err == nil && strings.Contains(string(decoded), "scope") {
			policy := map[string]any{}
			if err := json.Unmarshal(decoded, &policy); err != nil {
				t.Fatalf("policy is not JSON: %v", err)
			}
			return policy
		}
	}
	t.Fatalf("no encoded policy found in token %q", token)
	return nil
}

// ---- tool tests ----

func TestListObjects(t *testing.T) {
	fake := newFakeQiniu(t)
	client := newTestClient(t, fake, connectionConfig{})
	text, failed := callTool(t, client, "list_objects", map[string]any{"prefix": "docs/", "limit": 50})
	mustSucceed(t, "list_objects", text, failed)
	for _, expected := range []string{"docs/a.txt", "docs/b.bin", "12 B", "2.00 KiB", "text/plain", "低频存储", "disabled"} {
		if !strings.Contains(text, expected) {
			t.Errorf("list output missing %q:\n%s", expected, text)
		}
	}
	record := fake.recorded(t, http.MethodPost, "/list")
	if record.query.Get("bucket") != "bucket-a" || record.query.Get("prefix") != "docs/" || record.query.Get("limit") != "50" {
		t.Errorf("unexpected list query %v", record.query)
	}
	// Management APIs sign with QBox or Qiniu depending on the endpoint.
	if !strings.HasPrefix(record.authorization, "QBox AK:") && !strings.HasPrefix(record.authorization, "Qiniu AK:") {
		t.Errorf("list request not signed with the access key: %q", record.authorization)
	}
	fake.assertNoUnknown(t)

	fake.mu.Lock()
	fake.listMarker = "m2"
	fake.mu.Unlock()
	text, failed = callTool(t, client, "list_objects", map[string]any{})
	mustSucceed(t, "list_objects with marker", text, failed)
	if !strings.Contains(text, `marker="m2"`) {
		t.Errorf("marker hint missing: %s", text)
	}
	text, failed = callTool(t, client, "list_objects", map[string]any{"marker": "m2"})
	mustSucceed(t, "list_objects marker page", text, failed)
	if !strings.Contains(text, "docs/c.txt") {
		t.Errorf("second page missing: %s", text)
	}
}

func TestStatObjects(t *testing.T) {
	fake := newFakeQiniu(t)
	client := newTestClient(t, fake, connectionConfig{})
	text, failed := callTool(t, client, "stat_objects", map[string]any{"keys": []any{"docs/a.txt", "/docs/missing.txt"}})
	mustSucceed(t, "stat_objects", text, failed)
	for _, expected := range []string{"size:     12 B", "hash:     Ha", "md5:      ma", "docs/missing.txt\terror 612"} {
		if !strings.Contains(text, expected) {
			t.Errorf("stat output missing %q:\n%s", expected, text)
		}
	}
	record := fake.recorded(t, http.MethodPost, "/batch")
	if len(record.form["op"]) != 2 || !strings.HasPrefix(record.form["op"][1], "/stat/") {
		t.Errorf("unexpected batch ops %v", record.form["op"])
	}
	_, failed = callTool(t, client, "stat_objects", map[string]any{"keys": []any{}})
	mustFail(t, "stat_objects without keys", "keys required", failed)
}

func TestGetObjectPreviewAndSave(t *testing.T) {
	fake := newFakeQiniu(t)
	client := newTestClient(t, fake, connectionConfig{domain: fake.host()})

	text, failed := callTool(t, client, "get_object", map[string]any{"key": "docs/a.txt"})
	mustSucceed(t, "get_object", text, failed)
	if !strings.Contains(text, "hello") || !strings.Contains(text, "mimeType=text/plain") {
		t.Errorf("preview missing content:\n%s", text)
	}
	record := fake.recorded(t, http.MethodGet, "/docs/a.txt")
	if record.query.Get("token") != "" {
		t.Errorf("public bucket download should not be signed: %v", record.query)
	}

	fake.mu.Lock()
	fake.bucketPrivate = 1
	fake.mu.Unlock()
	privateClient := newTestClient(t, fake, connectionConfig{domain: fake.host()})
	text, failed = callTool(t, privateClient, "get_object", map[string]any{"key": "docs/a.txt"})
	mustSucceed(t, "get_object private", text, failed)
	signed := fake.recorded(t, http.MethodGet, "/docs/a.txt")
	if signed.query.Get("token") == "" || signed.query.Get("e") == "" {
		t.Errorf("private bucket download must carry e and token: %v", signed.query)
	}

	savePath := filepath.Join(t.TempDir(), "nested", "a.txt")
	text, failed = callTool(t, privateClient, "get_object", map[string]any{"key": "docs/a.txt", "save_path": savePath})
	mustSucceed(t, "get_object save", text, failed)
	saved, err := os.ReadFile(savePath)
	if err != nil || string(saved) != "hello world" {
		t.Fatalf("saved file mismatch: %q %v", saved, err)
	}
	if !strings.Contains(text, "sha256=") || !strings.Contains(text, "11 B") {
		t.Errorf("save summary incomplete: %s", text)
	}
	_, failed = callTool(t, privateClient, "get_object", map[string]any{"key": "docs/a.txt", "save_path": savePath})
	mustFail(t, "get_object save without overwrite", "already exists", failed)
	text, failed = callTool(t, privateClient, "get_object", map[string]any{"key": "docs/a.txt", "save_path": savePath, "overwrite": true})
	mustSucceed(t, "get_object save overwrite", text, failed)
	_, failed = callTool(t, privateClient, "get_object", map[string]any{"key": "docs/a.txt", "save_path": "relative.txt"})
	mustFail(t, "get_object relative save_path", "absolute", failed)
}

func TestUploadObject(t *testing.T) {
	fake := newFakeQiniu(t)
	client := newTestClient(t, fake, connectionConfig{})
	text, failed := callTool(t, client, "upload_object", map[string]any{"key": "/notes/x.txt", "content": "hello"})
	mustSucceed(t, "upload_object", text, failed)
	for _, expected := range []string{"bucket-a/notes/x.txt", "hash=Uh", "5 bytes"} {
		if !strings.Contains(text, expected) {
			t.Errorf("upload output missing %q: %s", expected, text)
		}
	}
	record := fake.recorded(t, http.MethodPost, "/")
	if record.form.Get("key") != "notes/x.txt" || !strings.HasPrefix(record.form.Get("token"), "AK:") {
		t.Errorf("upload form unexpected: %v", record.form)
	}
	policy := decodeUploadPolicy(t, record.form.Get("token"))
	if policy["scope"] != "bucket-a:notes/x.txt" || policy["insertOnly"] != float64(1) {
		t.Errorf("upload policy unexpected: %v", policy)
	}

	_, failed = callTool(t, client, "upload_object", map[string]any{"key": "a", "local_path": "x", "content": "y"})
	mustFail(t, "upload both sources", "exactly one", failed)
	_, failed = callTool(t, client, "upload_object", map[string]any{"key": "a"})
	mustFail(t, "upload no source", "exactly one", failed)
	_, failed = callTool(t, client, "upload_object", map[string]any{"key": "a", "local_path": "relative.txt"})
	mustFail(t, "upload relative path", "absolute", failed)
	_, failed = callTool(t, client, "upload_object", map[string]any{"key": "a", "local_path": filepath.Join(t.TempDir())})
	mustFail(t, "upload directory", "file", failed)
}

func TestUploadLocalFile(t *testing.T) {
	fake := newFakeQiniu(t)
	client := newTestClient(t, fake, connectionConfig{})
	local := filepath.Join(t.TempDir(), "data.json")
	if err := os.WriteFile(local, []byte(`{"a":1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	text, failed := callTool(t, client, "upload_object", map[string]any{"key": "d/data.json", "local_path": local, "overwrite": true})
	mustSucceed(t, "upload_object local", text, failed)
	record := fake.recorded(t, http.MethodPost, "/")
	policy := decodeUploadPolicy(t, record.form.Get("token"))
	if _, hasInsertOnly := policy["insertOnly"]; hasInsertOnly {
		t.Errorf("overwrite=true must not set insertOnly: %v", policy)
	}
}

func TestCopyMoveDeleteAndFetch(t *testing.T) {
	fake := newFakeQiniu(t)
	client := newTestClient(t, fake, connectionConfig{})
	text, failed := callTool(t, client, "copy_object", map[string]any{"source_key": "docs/a.txt", "dest_key": "docs/copy.txt"})
	mustSucceed(t, "copy_object", text, failed)
	if !strings.Contains(text, "bucket-a/docs/a.txt -> bucket-a/docs/copy.txt") {
		t.Errorf("copy summary: %s", text)
	}
	if record := fake.recorded(t, http.MethodPost, "/copy/"); strings.Contains(record.path, "/force") {
		t.Errorf("copy without overwrite must not force: %s", record.path)
	}
	text, failed = callTool(t, client, "move_object", map[string]any{"source_key": "docs/a.txt", "dest_bucket": "bucket-b", "overwrite": true})
	mustSucceed(t, "move_object", text, failed)
	if !strings.Contains(text, "bucket-a/docs/a.txt -> bucket-b/docs/a.txt") {
		t.Errorf("move summary: %s", text)
	}
	if record := fake.recorded(t, http.MethodPost, "/move/"); !strings.HasSuffix(record.path, "/force/true") {
		t.Errorf("move with overwrite must force: %s", record.path)
	}
	text, failed = callTool(t, client, "fetch_url", map[string]any{"url": "https://example.com/a.txt", "key": "fetched.txt"})
	mustSucceed(t, "fetch_url", text, failed)
	if !strings.Contains(text, "bucket-a/fetched.txt") || !strings.Contains(text, "hash=Fh") {
		t.Errorf("fetch summary: %s", text)
	}
	_, failed = callTool(t, client, "fetch_url", map[string]any{"url": "ftp://example.com/a.txt"})
	mustFail(t, "fetch non-http url", "http(s)", failed)

	text, failed = callTool(t, client, "delete_objects", map[string]any{"keys": []any{"docs/a.txt", "docs/missing.txt"}})
	mustSucceed(t, "delete_objects", text, failed)
	if !strings.Contains(text, "1/2 objects deleted") || !strings.Contains(text, "docs/missing.txt\tfailed (HTTP 612") {
		t.Errorf("delete summary: %s", text)
	}
}

func TestReadOnlyConnectionBlocksMutations(t *testing.T) {
	fake := newFakeQiniu(t)
	client := newTestClient(t, fake, connectionConfig{readOnly: true})
	for name, arguments := range map[string]map[string]any{
		"upload_object":  {"key": "k", "content": "x"},
		"fetch_url":      {"url": "https://example.com/a"},
		"copy_object":    {"source_key": "k"},
		"move_object":    {"source_key": "k"},
		"delete_objects": {"keys": []any{"k"}},
		"refresh_urls":   {"urls": []any{"https://cdn.example.com/a"}},
		"prefetch_urls":  {"urls": []any{"https://cdn.example.com/a"}},
	} {
		_, failed := callTool(t, client, name, arguments)
		if !failed {
			t.Errorf("%s must be blocked on a read-only connection", name)
		}
	}
	if len(fake.requests) != 0 {
		t.Errorf("read-only connection must not reach the API: %+v", fake.requests)
	}
	text, failed := callTool(t, client, "list_objects", nil)
	mustSucceed(t, "list_objects on read-only", text, failed)
}

func TestLinkTools(t *testing.T) {
	client := newTestClient(t, newFakeQiniu(t), connectionConfig{domain: "cdn.example.com"})
	text, failed := callTool(t, client, "sign_private_url", map[string]any{"key": "a b.png", "query": "imageMogr2/thumbnail/200x"})
	mustSucceed(t, "sign_private_url", text, failed)
	if !strings.Contains(text, "https://cdn.example.com/a%20b.png?imageMogr2/thumbnail/200x&e=") || !strings.Contains(text, "&token=AK:") {
		t.Errorf("private link: %s", text)
	}
	text, failed = callTool(t, client, "build_image_url", map[string]any{"key": "p.jpg", "width": 200, "height": 0, "format": "webp"})
	mustSucceed(t, "build_image_url", text, failed)
	if !strings.Contains(text, "https://cdn.example.com/p.jpg?imageView2/2/w/200/format/webp") {
		t.Errorf("image link: %s", text)
	}
	_, failed = callTool(t, client, "build_image_url", map[string]any{"key": "p.jpg"})
	mustFail(t, "build_image_url without size", "width or height", failed)
	_, failed = callTool(t, client, "sign_private_url", map[string]any{"key": "a", "query": "bad query\r\n"})
	mustFail(t, "sign_private_url bad query", "query", failed)
	anonymous := newTestClient(t, newFakeQiniu(t), connectionConfig{domain: "", bucket: "bucket-a"})
	_, failed = callTool(t, anonymous, "sign_private_url", map[string]any{"key": "a"})
	mustFail(t, "sign_private_url without domain", "domain is required", failed)
}

func TestBucketAndCDNTools(t *testing.T) {
	fake := newFakeQiniu(t)
	client := newTestClient(t, fake, connectionConfig{})
	text, failed := callTool(t, client, "get_bucket_info", map[string]any{})
	mustSucceed(t, "get_bucket_info", text, failed)
	for _, expected := range []string{"bucket:      bucket-a", "region:      z0", "private:     false", "cdn.example.com", "cdn2.example.com", "quota:       size=1.00 GiB count=100"} {
		if !strings.Contains(text, expected) {
			t.Errorf("bucket info missing %q:\n%s", expected, text)
		}
	}
	text, failed = callTool(t, client, "list_buckets", map[string]any{"prefix": "bucket-a"})
	mustSucceed(t, "list_buckets", text, failed)
	if strings.Contains(text, "bucket-b") || !strings.Contains(text, "bucket-a") {
		t.Errorf("list_buckets prefix filter: %s", text)
	}

	originalFusionHost := cdn.FusionHost
	cdn.FusionHost = fake.server.URL
	t.Cleanup(func() { cdn.FusionHost = originalFusionHost })

	text, failed = callTool(t, client, "refresh_urls", map[string]any{"urls": []any{"https://cdn.example.com/a.js"}, "dirs": []any{"https://cdn.example.com/js"}})
	mustSucceed(t, "refresh_urls", text, failed)
	for _, expected := range []string{"req-refresh", "url quota left today: 99/100", "dir quota left today: 10/10"} {
		if !strings.Contains(text, expected) {
			t.Errorf("refresh output missing %q: %s", expected, text)
		}
	}
	refresh := fake.recorded(t, http.MethodPost, "/v2/tune/refresh")
	var payload map[string][]string
	if err := json.Unmarshal(refresh.body, &payload); err != nil {
		t.Fatalf("refresh body: %v", err)
	}
	if len(payload["urls"]) != 1 || payload["dirs"][0] != "https://cdn.example.com/js/" {
		t.Errorf("refresh body unexpected: %s", refresh.body)
	}
	if !strings.HasPrefix(refresh.authorization, "QBox AK:") {
		t.Errorf("refresh not signed: %q", refresh.authorization)
	}
	text, failed = callTool(t, client, "prefetch_urls", map[string]any{"urls": []any{"https://cdn.example.com/a.js"}})
	mustSucceed(t, "prefetch_urls", text, failed)
	if !strings.Contains(text, "prefetch quota left today: 9/10") {
		t.Errorf("prefetch output: %s", text)
	}
	_, failed = callTool(t, client, "refresh_urls", map[string]any{})
	mustFail(t, "refresh without targets", "at least one", failed)
	_, failed = callTool(t, client, "prefetch_urls", map[string]any{"urls": []any{"not-a-url"}})
	mustFail(t, "prefetch invalid url", "http(s)", failed)
	fake.assertNoUnknown(t)
}

// ---- dispatch and lifecycle ----

func TestLifecycleConnectionBuildsTransientClient(t *testing.T) {
	fake := newFakeQiniu(t)
	p := &plugin{clients: map[string]*qiniuClient{}}
	values := map[string]any{
		"tool":      "list_objects",
		"arguments": map[string]any{},
		"lifecycle": map[string]any{"connection": map[string]any{
			"id":              "saved-1",
			"username":        "AK",
			"password":        "SK",
			"external_config": map[string]any{"bucket": "bucket-a", "region": "z0", "connect_timeout_secs": json.Number("5")},
		}},
	}
	// The transient client builds its own HTTP stack; point it at the fake
	// server through a transport override so no real network is touched.
	original := newClient
	newClient = func(configuration connectionConfig) *qiniuClient { return newTestClient(t, fake, configuration) }
	t.Cleanup(func() { newClient = original })
	result, pluginError := p.callMCPTool(values)
	if pluginError != nil {
		t.Fatalf("plugin error: %s", pluginError.Message)
	}
	payload := result.(map[string]any)
	if payload["isError"] == true {
		t.Fatalf("lifecycle call failed: %#v", payload)
	}
	if _, err := p.resolveMCPClient(map[string]any{"connectionId": "nope"}); err == nil {
		t.Fatal("unknown connectionId must fail")
	}
	empty := &plugin{clients: map[string]*qiniuClient{}}
	if _, err := empty.resolveMCPClient(map[string]any{}); err == nil {
		t.Fatal("no connection must fail")
	}
}

func TestConnectionLifecycle(t *testing.T) {
	fake := newFakeQiniu(t)
	original := newClient
	newClient = func(configuration connectionConfig) *qiniuClient { return newTestClient(t, fake, configuration) }
	t.Cleanup(func() { newClient = original })

	p := &plugin{clients: map[string]*qiniuClient{}}
	connection := map[string]any{"id": "c9", "username": "AK", "password": "SK", "external_config": map[string]any{"bucket": "bucket-a", "region": "z0"}}
	provider := map[string]any{"id": connectionProviderID, "databaseType": connectionDatabaseType}

	result, pluginError := p.testConnection(map[string]any{"connection": connection, "provider": provider})
	if pluginError != nil {
		t.Fatalf("test failed: %s", pluginError.Message)
	}
	if result.(map[string]any)["message"] != "Qiniu Kodo connection succeeded (bucket bucket-a, region z0)" {
		t.Errorf("unexpected message: %#v", result)
	}
	if _, pluginError := p.testConnection(map[string]any{"connection": connection, "provider": map[string]any{"id": "other"}}); pluginError == nil {
		t.Error("foreign provider must be rejected")
	}
	result, pluginError = p.connect(map[string]any{"connection": connection, "provider": provider})
	if pluginError != nil {
		t.Fatalf("connect failed: %s", pluginError.Message)
	}
	if p.connectedClient("c9") == nil {
		t.Fatal("connect did not register the client")
	}
	status, pluginError := p.withClient(map[string]any{"connectionId": "c9"}, func(client *qiniuClient) (any, error) {
		ctx, cancel := requestContext(5 * time.Second)
		defer cancel()
		return client.status(ctx)
	})
	if pluginError != nil {
		t.Fatalf("status failed: %s", pluginError.Message)
	}
	if status.(map[string]any)["accessKey"] != "****" {
		t.Errorf("short access key must be masked: %#v", status)
	}
	if maskAccessKey("ABCDEFGHijklmnop") != "ABCD…mnop" {
		t.Errorf("mask format: %s", maskAccessKey("ABCDEFGHijklmnop"))
	}
	if _, pluginError := p.disconnect(map[string]any{"connection": connection}); pluginError != nil {
		t.Fatalf("disconnect failed: %s", pluginError.Message)
	}
	if p.connectedClient("c9") != nil {
		t.Fatal("disconnect did not drop the client")
	}
}

func TestHandleRoutes(t *testing.T) {
	p := &plugin{clients: map[string]*qiniuClient{}}
	if _, pluginError := p.Handle(dbxpluginsdk.RequestContext{}, "qiniu/tools", nil, nil); pluginError != nil {
		t.Fatalf("qiniu/tools: %s", pluginError.Message)
	}
	if _, pluginError := p.Handle(dbxpluginsdk.RequestContext{}, "mcp/tools", nil, nil); pluginError != nil {
		t.Fatalf("mcp/tools: %s", pluginError.Message)
	}
	if _, pluginError := p.Handle(dbxpluginsdk.RequestContext{}, "nope/nope", nil, nil); pluginError == nil {
		t.Fatal("unknown method must return method-not-found")
	}
	result, pluginError := p.Handle(dbxpluginsdk.RequestContext{}, "mcp/call", json.RawMessage(`{"tool":"nope"}`), nil)
	if pluginError != nil {
		t.Fatalf("mcp/call: %s", pluginError.Message)
	}
	if result.(map[string]any)["isError"] != true {
		t.Fatalf("unknown tool must report isError: %#v", result)
	}
	result, pluginError = p.Handle(dbxpluginsdk.RequestContext{}, "mcp/call", json.RawMessage(`{"tool":"list_objects","arguments":"bad"}`), nil)
	if pluginError != nil || result.(map[string]any)["isError"] != true {
		t.Fatalf("non-object arguments must report isError: %#v", result)
	}
	result, pluginError = p.Handle(dbxpluginsdk.RequestContext{}, "mcp/call", json.RawMessage(`{"tool":"list_objects","arguments":{"limit":"abc"}}`), nil)
	if pluginError != nil || result.(map[string]any)["isError"] != true {
		t.Fatalf("bad argument must report isError: %#v", result)
	}
}

func TestRunWithContextTimesOut(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := runWithContext(ctx, func() (int, error) {
		time.Sleep(2 * time.Second)
		return 0, nil
	})
	if err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("expected cancellation, got %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("runWithContext waited for the slow call")
	}
}

func TestFormatHelpers(t *testing.T) {
	if formatSize(0) != "0 B" || formatSize(1536) != "1.50 KiB" {
		t.Errorf("formatSize: %s %s", formatSize(0), formatSize(1536))
	}
	if got := formatPutTime(17000000000000000); got != "2023-11-14T22:13:20Z" {
		t.Errorf("formatPutTime: %s", got)
	}
}
