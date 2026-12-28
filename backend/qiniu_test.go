package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/qiniu/go-sdk/v7/cdn"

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

// TestManifestFilesystemBinding pins the wiring the host relies on: the
// connection provider must reference a declared filesystem provider, whose
// scheme and root URI must agree with the sidecar's URI handling.
func TestManifestFilesystemBinding(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "manifest.json"))
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	var manifest struct {
		Contributions []map[string]any `json:"contributions"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatalf("parse manifest: %v", err)
	}
	providers := map[string]bool{}
	workbenches := map[string]bool{}
	connectionProviders := 0
	for _, contribution := range manifest.Contributions {
		if contribution["type"] == "workbench" {
			workbenches[contribution["id"].(string)] = true
		}
		switch contribution["type"] {
		case "filesystem-provider":
			if contribution["id"] != filesystemProviderID {
				t.Errorf("filesystem provider id %v does not match the sidecar constant %q", contribution["id"], filesystemProviderID)
			}
			schemes, _ := contribution["schemes"].([]any)
			if len(schemes) != 1 || schemes[0] != filesystemScheme {
				t.Errorf("filesystem provider must declare the %q scheme only: %v", filesystemScheme, schemes)
			}
			root, _ := contribution["root_uri"].(string)
			if !strings.HasPrefix(root, filesystemScheme+":/") {
				t.Errorf("root_uri must use the %q scheme: %q", filesystemScheme, root)
			}
			capabilities, _ := contribution["capabilities"].([]any)
			declared := map[string]bool{}
			for _, capability := range capabilities {
				declared[capability.(string)] = true
			}
			for _, needed := range []string{"read", "write", "delete", "rename", "mkdir"} {
				if !declared[needed] {
					t.Errorf("filesystem provider should declare %q", needed)
				}
			}
			providers[contribution["id"].(string)] = true
		case "connection-provider":
			connectionProviders++
			if bound, _ := contribution["filesystem_provider"].(string); !providers[bound] && bound != filesystemProviderID {
				t.Errorf("connection provider references undeclared filesystem provider %q", bound)
			}
			if bound, _ := contribution["filesystem_provider"].(string); bound == "" {
				t.Error("the connection provider must keep the filesystem binding for the DBX file manager")
			}
		}
	}
	if connectionProviders != 1 {
		t.Errorf("expected one connection provider, found %d", connectionProviders)
	}
	if len(workbenches) != 1 {
		t.Errorf("expected exactly one workbench contribution, found %d", len(workbenches))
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

	mapCases := []struct {
		raw      string
		expected map[string]string
		fail     string
	}{
		{raw: "Bucket-B=CDN.Ex.com", expected: map[string]string{"bucket-b": "cdn.ex.com"}},
		{raw: "abc= x1.com ; def : x2.com", expected: map[string]string{"abc": "x1.com", "def": "x2.com"}},
		{raw: "abc=x.com\nbkt=y.com", expected: map[string]string{"abc": "x.com", "bkt": "y.com"}},
		{raw: "abc=", fail: "must be bucket=domain"},
		{raw: "nonsense", fail: "must be bucket=domain"},
		{raw: "abc=x.com;ab=y.com", fail: "invalid bucket"},
	}
	for _, mapCase := range mapCases {
		values := map[string]any{"connection": map[string]any{
			"id": "c3", "username": "ak", "password": "sk",
			"external_config": map[string]any{"domain_map": mapCase.raw},
		}}
		configuration, pluginError = parseConnectionConfig(values)
		if mapCase.fail != "" {
			if pluginError == nil || !strings.Contains(pluginError.Message, mapCase.fail) {
				t.Errorf("domain map %q: expected failure %q, got %v", mapCase.raw, mapCase.fail, pluginError)
			}
			continue
		}
		if pluginError != nil {
			t.Errorf("domain map %q rejected: %s", mapCase.raw, pluginError.Message)
			continue
		}
		if len(configuration.domainMap) != len(mapCase.expected) {
			t.Errorf("domain map %q parsed as %v", mapCase.raw, configuration.domainMap)
			continue
		}
		for bucket, domain := range mapCase.expected {
			if configuration.domainMap[bucket] != domain {
				t.Errorf("domain map %q: %s -> %q, want %q", mapCase.raw, bucket, configuration.domainMap[bucket], domain)
			}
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
	// Leading slashes are preserved: those keys really exist in some
	// buckets and must stay addressable.
	if key, err := normalizeKey("  /docs/a.txt "); err != nil || key != "/docs/a.txt" {
		t.Fatalf("normalizeKey: %q %v", key, err)
	}
	if key, err := normalizeKey("/"); err != nil || key != "/" {
		t.Fatalf("normalizeKey bare slash: %q %v", key, err)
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

// ---- tool tests ----

func TestListObjects(t *testing.T) {
	fake := newFakeQiniu(t)
	client := newTestClient(t, fake, connectionConfig{})
	text, failed := callTool(t, client, "list_objects", map[string]any{"prefix": "docs/", "limit": 50})
	mustSucceed(t, "list_objects", text, failed)
	for _, expected := range []string{"docs/a.txt", "docs/b.bin", "11 B", "3 B", "text/plain", "enabled"} {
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
	fake.pageSize = 1
	fake.mu.Unlock()
	text, failed = callTool(t, client, "list_objects", map[string]any{})
	mustSucceed(t, "list_objects with marker", text, failed)
	if !strings.Contains(text, `marker="docs/a.txt"`) || strings.Contains(text, "docs/b.bin") {
		t.Errorf("first page should hold one item and a marker: %s", text)
	}
	text, failed = callTool(t, client, "list_objects", map[string]any{"marker": "docs/a.txt"})
	mustSucceed(t, "list_objects marker page", text, failed)
	if !strings.Contains(text, "docs/b.bin") || strings.Contains(text, "docs/a.txt") {
		t.Errorf("second page missing: %s", text)
	}
}

func TestStatObjects(t *testing.T) {
	fake := newFakeQiniu(t)
	client := newTestClient(t, fake, connectionConfig{})
	text, failed := callTool(t, client, "stat_objects", map[string]any{"keys": []any{"docs/a.txt", "/docs/missing.txt"}})
	mustSucceed(t, "stat_objects", text, failed)
	for _, expected := range []string{"size:     11 B (11 bytes)", "hash:     H11", "md5:      ma", "docs/missing.txt\terror 612"} {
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
	fake.private["bucket-a"] = true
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
	text, failed = callTool(t, client, "move_object", map[string]any{"source_key": "docs/copy.txt", "dest_bucket": "bucket-b", "overwrite": true})
	mustSucceed(t, "move_object", text, failed)
	if !strings.Contains(text, "bucket-a/docs/copy.txt -> bucket-b/docs/copy.txt") {
		t.Errorf("move summary: %s", text)
	}
	if fake.object("bucket-b", "docs/copy.txt") == nil || fake.object("bucket-a", "docs/copy.txt") != nil {
		t.Errorf("move must relocate the object")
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

// With a delimiter the level's subfolders come back as common prefixes;
// the list tool must surface them or an AI caller never sees folders.
func TestListObjectsWithDirectories(t *testing.T) {
	fake := newFakeQiniu(t)
	client := newTestClient(t, fake, connectionConfig{})
	text, failed := callTool(t, client, "list_objects", map[string]any{"delimiter": "/", "limit": 50})
	mustSucceed(t, "list_objects delimiter", text, failed)
	if !strings.Contains(text, "directory\ndocs/\n") {
		t.Errorf("delimiter listing must include the docs/ directory:\n%s", text)
	}
	if !strings.Contains(text, "0 objects, 1 directories") {
		t.Errorf("header should count objects and directories:\n%s", text)
	}
}

// A hand-configured domain map is authoritative: buckets missing from it
// must not silently reuse the connection domain — that domain serves
// another bucket and yields misleading 404s (seen live: iipcloud-zhiyi's
// CDN answering for iipcloud-zhiyi-test objects).
func TestResolveDomainMapIsAuthoritative(t *testing.T) {
	fake := newFakeQiniu(t)
	client := newTestClient(t, fake, connectionConfig{domain: "fallback.example.com"})
	client.cfg.domainMap = map[string]string{"bucket-a": "cdn.example.com"}

	if got, err := client.resolveDomain(context.Background(), "bucket-a", ""); err != nil || got != "cdn.example.com" {
		t.Fatalf("mapped bucket: %q %v", got, err)
	}
	// bucket-zz has no map entry and no bound domains (the fake rejects
	// the lookup), so resolution must stop instead of reusing the
	// connection domain.
	if got, err := client.resolveDomain(context.Background(), "bucket-zz", ""); err != nil || got != "" {
		t.Fatalf("unmapped bucket must not fall back to the connection domain: %q %v", got, err)
	}

	// The connection domain never applies to other buckets, map or not —
	// callers fall back to origin download or a clear error instead.
	plain := newTestClient(t, fake, connectionConfig{domain: "fallback.example.com"})
	if got, err := plain.resolveDomain(context.Background(), "bucket-zz", ""); err != nil || got != "" {
		t.Fatalf("connection domain must not serve other buckets: %q %v", got, err)
	}
}

// The workbench's domain map persists plugin-side and wins over the
// connection form — including after a reconnect, so MCP/AI tools resolve
// identically to the workbench.
func TestWorkbenchDomainMapPersists(t *testing.T) {
	t.Setenv("DBX_PLUGIN_DATA_DIR", t.TempDir())
	fake := newFakeQiniu(t)
	client := newTestClient(t, fake, connectionConfig{id: "c1", domain: "conn.example.com", domainMap: map[string]string{"bucket-a": "conn-map.example.com"}})
	p := &plugin{clients: map[string]*qiniuClient{"c1": client}}

	result, pluginError := p.uiSetDomainMap(map[string]any{
		"connectionId": "c1",
		"map":          map[string]any{"bucket-a": "mapped.example.com", "bucket-b": "  "},
	})
	if pluginError != nil {
		t.Fatalf("domain-map/set: %s", pluginError.Message)
	}
	if saved := result.(map[string]any)["domainMap"].(map[string]string); len(saved) != 1 || saved["bucket-a"] != "mapped.example.com" {
		t.Fatalf("blank entries must be dropped: %+v", saved)
	}
	if got, err := client.resolveDomain(context.Background(), "bucket-a", ""); err != nil || got != "mapped.example.com" {
		t.Fatalf("workbench map must win on the live client: %q %v", got, err)
	}

	// A reconnect (fresh client, same connection id) reloads the file.
	reconnected := newTestClient(t, fake, connectionConfig{id: "c1", domain: "conn.example.com", domainMap: map[string]string{"bucket-a": "conn-map.example.com"}})
	if got, err := reconnected.resolveDomain(context.Background(), "bucket-a", ""); err != nil || got != "mapped.example.com" {
		t.Fatalf("persisted map must survive reconnects: %q %v", got, err)
	}
	buckets, pluginError := p.uiBuckets(map[string]any{"connectionId": "c1"})
	if pluginError != nil {
		t.Fatalf("buckets: %s", pluginError.Message)
	}
	merged := buckets.(map[string]any)["domainMap"].(map[string]string)
	if merged["bucket-a"] != "mapped.example.com" {
		t.Fatalf("bucket list must report the merged map: %+v", merged)
	}
}
