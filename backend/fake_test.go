package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	clientv1 "github.com/qiniu/go-sdk/v7/client"
	"github.com/qiniu/go-sdk/v7/storage"
)

// ---- fake Qiniu API ----
//
// The fake is a small in-memory object store: buckets hold objects, /list
// groups by delimiter and pages by marker, /batch mutates the store, form
// uploads add objects and GET serves them with Range support.

type fakeObject struct {
	data        []byte
	contentType string
	putTime     int64
	hash        string
}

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
	server   *httptest.Server
	mu       sync.Mutex
	requests []recordedRequest
	unknown  []string

	store   map[string]map[string]*fakeObject
	private map[string]bool
	// pageSize, when set, caps /list pages to emulate server-side paging.
	pageSize int
}

func newFakeQiniu(t *testing.T) *fakeQiniu {
	fake := &fakeQiniu{
		store:   map[string]map[string]*fakeObject{},
		private: map[string]bool{},
	}
	fake.put("bucket-a", "docs/a.txt", "hello world", "text/plain")
	fake.put("bucket-a", "docs/b.bin", "\x00\x01\x02", "application/octet-stream")
	fake.server = httptest.NewServer(http.HandlerFunc(fake.handle))
	t.Cleanup(fake.server.Close)
	return fake
}

func (f *fakeQiniu) put(bucket, key, content, contentType string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.store[bucket] == nil {
		f.store[bucket] = map[string]*fakeObject{}
	}
	f.store[bucket][key] = &fakeObject{
		data:        []byte(content),
		contentType: contentType,
		putTime:     17000000000000000,
		hash:        "H" + strconv.Itoa(len(content)),
	}
}

func (f *fakeQiniu) object(bucket, key string) *fakeObject {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.store[bucket][key]
}

func (f *fakeQiniu) keys(bucket string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	keys := make([]string, 0, len(f.store[bucket]))
	for key := range f.store[bucket] {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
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
	var uploadBody []byte
	var uploadContentType string
	// Form bodies must be parsed before anything reads the stream; only
	// non-form payloads (JSON) are kept raw.
	switch contentType := r.Header.Get("Content-Type"); {
	case strings.HasPrefix(contentType, "multipart/form-data"):
		if err := r.ParseMultipartForm(32 << 20); err == nil {
			record.form = r.MultipartForm.Value
			if files := r.MultipartForm.File["file"]; len(files) > 0 {
				if file, err := files[0].Open(); err == nil {
					uploadBody, _ = io.ReadAll(io.LimitReader(file, 8<<20))
					file.Close()
				}
				uploadContentType = files[0].Header.Get("Content-Type")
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
		f.mu.Lock()
		buckets := make([]string, 0, len(f.store))
		for bucket := range f.store {
			buckets = append(buckets, bucket)
		}
		f.mu.Unlock()
		sort.Strings(buckets)
		writeJSON(http.StatusOK, buckets)
	case strings.HasPrefix(path, "/v2/bucketInfo"):
		f.mu.Lock()
		private := 0
		if f.private[r.URL.Query().Get("bucket")] {
			private = 1
		}
		f.mu.Unlock()
		writeJSON(http.StatusOK, map[string]any{"private": private, "protected": 0, "max_age": 86400, "ctime": "2025-01-01T00:00:00+08:00", "region": "z0"})
	case strings.HasPrefix(path, "/getbucketquota"):
		writeJSON(http.StatusOK, map[string]any{"size": 1073741824, "count": 100})
	case strings.Contains(path, "domain"):
		// Like the real API, buckets carry their own bound-domain lists;
		// unknown buckets get rejected so callers fall through.
		switch parameters.Get("bucket") {
		case "bucket-a":
			writeJSON(http.StatusOK, []map[string]any{{"domain": "cdn.example.com", "tbl": "bucket-a"}, {"domain": "cdn2.example.com", "tbl": "bucket-a"}})
		case "bucket-b":
			writeJSON(http.StatusOK, []map[string]any{{"domain": "bound-b.example.com", "tbl": "bucket-b"}})
		default:
			writeJSON(http.StatusBadRequest, map[string]any{"error": "invalid args", "error_code": "InvalidArguments"})
		}
	case path == "/v4/query" || path == "/v2/query":
		writeJSON(http.StatusOK, map[string]any{"hosts": []map[string]any{{"region": "z0", "up": map[string]any{"domains": []string{"up.qiniup.com"}}, "io": map[string]any{"domains": []string{"iovip.qiniuio.com"}}, "rs": map[string]any{"domains": []string{"rs-z0.qiniuapi.com"}}, "rsf": map[string]any{"domains": []string{"rsf-z0.qiniuapi.com"}}}}, "ttl": 86400})
	case path == "/list":
		f.handleList(w, r, parameters)
	case path == "/batch":
		responses := make([]map[string]any, 0)
		for _, operation := range r.PostForm["op"] {
			responses = append(responses, f.applyOperation(operation))
		}
		writeJSON(http.StatusOK, responses)
	case strings.HasPrefix(path, "/copy/") || strings.HasPrefix(path, "/move/"):
		segments := strings.Split(strings.Trim(path, "/"), "/")
		operation := "copy"
		if strings.HasPrefix(path, "/move/") {
			operation = "move"
		}
		encoded := []string{}
		for _, segment := range segments[1:] {
			if decoded, err := base64.URLEncoding.DecodeString(segment); err == nil {
				encoded = append(encoded, string(decoded))
			}
		}
		force := strings.HasSuffix(path, "/force/true") || strings.HasSuffix(path, "/force/1")
		if len(encoded) >= 2 {
			response := f.applyOperation(operation + "/" + base64.URLEncoding.EncodeToString([]byte(encoded[0])) + "/" + base64.URLEncoding.EncodeToString([]byte(encoded[1])) + "/force/" + strconv.FormatBool(force))
			// Qiniu reports management failures such as 612/614 as the HTTP status.
			if code, _ := response["code"].(int); code != 200 {
				writeJSON(code, map[string]any{"error": "operation failed"})
				return
			}
		}
		writeJSON(http.StatusOK, map[string]any{})
	case strings.HasPrefix(path, "/fetch/"):
		f.put("bucket-a", "fetched.txt", "fetched data", "text/plain")
		writeJSON(http.StatusOK, map[string]any{"hash": "Fh", "fsize": 11, "mimeType": "text/plain", "key": "fetched.txt"})
	case r.Method == http.MethodPost && path == "/":
		key := record.form.Get("key")
		f.put("bucket-a", key, string(uploadBody), uploadContentType)
		writeJSON(http.StatusOK, map[string]any{"key": key, "hash": "Uh", "fsize": strconv.Itoa(len(uploadBody)), "mimeType": uploadContentType})
	case r.Method == http.MethodGet:
		f.handleDownload(w, r)
	default:
		f.mu.Lock()
		f.unknown = append(f.unknown, r.Method+" "+r.Host+path)
		f.mu.Unlock()
		writeJSON(http.StatusNotFound, map[string]any{"error": "unknown fake endpoint"})
	}
}

// handleList emulates Qiniu's /list: prefix filter, delimiter grouping,
// marker paging and a limit that counts prefixes and items together.
func (f *fakeQiniu) handleList(w http.ResponseWriter, r *http.Request, parameters url.Values) {
	bucket := parameters.Get("bucket")
	prefix := parameters.Get("prefix")
	delimiter := parameters.Get("delimiter")
	marker := parameters.Get("marker")
	limit, _ := strconv.Atoi(parameters.Get("limit"))
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	type row struct {
		token string // key or prefix used as the next marker
		name  string
		dir   bool
		item  *fakeObject
	}
	rows := []row{}
	seenPrefix := map[string]bool{}
	for _, key := range f.keys(bucket) {
		if !strings.HasPrefix(key, prefix) || (marker != "" && key <= marker) {
			continue
		}
		rest := key[len(prefix):]
		if delimiter != "" && key != prefix {
			if index := strings.Index(rest, delimiter); index >= 0 {
				common := prefix + rest[:index+len(delimiter)]
				if !seenPrefix[common] {
					seenPrefix[common] = true
					rows = append(rows, row{token: common, name: common, dir: true})
				}
				continue
			}
		}
		rows = append(rows, row{token: key, name: key, item: f.object(bucket, key)})
	}
	if f.pageSize > 0 && len(rows) > f.pageSize {
		limit = f.pageSize
	}
	nextMarker := ""
	if len(rows) > limit {
		rows = rows[:limit]
		nextMarker = rows[limit-1].token
		if rows[limit-1].dir {
			// Keys under a listed prefix all sort before this sentinel, so
			// the next page does not report the same folder again.
			nextMarker += "￿"
		}
	}
	items := make([]map[string]any, 0)
	prefixes := make([]string, 0)
	for _, entry := range rows {
		if entry.dir {
			prefixes = append(prefixes, entry.name)
			continue
		}
		items = append(items, map[string]any{
			"key": entry.name, "putTime": entry.item.putTime, "hash": entry.item.hash, "fsize": len(entry.item.data),
			"mimeType": entry.item.contentType, "type": 0, "status": 0,
		})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "commonPrefixes": prefixes, "marker": nextMarker})
}

// applyOperation performs one batch entry: stat, delete, copy or move.
func (f *fakeQiniu) applyOperation(operation string) map[string]any {
	segments := strings.Split(strings.Trim(operation, "/"), "/")
	if len(segments) < 2 {
		return map[string]any{"code": 400, "data": map[string]any{"error": "bad operation"}}
	}
	decode := func(encoded string) (string, string) {
		decoded, err := base64.URLEncoding.DecodeString(encoded)
		if err != nil {
			return "", ""
		}
		bucket, key, _ := strings.Cut(string(decoded), ":")
		return bucket, key
	}
	switch segments[0] {
	case "stat":
		bucket, key := decode(segments[1])
		if object := f.object(bucket, key); object != nil {
			return map[string]any{"code": 200, "data": map[string]any{"fsize": len(object.data), "hash": object.hash, "mimeType": object.contentType, "putTime": object.putTime, "md5": "ma", "type": 0, "status": 0}}
		}
		return map[string]any{"code": 612, "data": map[string]any{"error": "no such file or directory"}}
	case "delete":
		bucket, key := decode(segments[1])
		f.mu.Lock()
		_, existed := f.store[bucket][key]
		delete(f.store[bucket], key)
		f.mu.Unlock()
		if !existed {
			return map[string]any{"code": 612, "data": map[string]any{"error": "no such file or directory"}}
		}
		return map[string]any{"code": 200}
	case "copy", "move":
		// copy/<src>/<dst>/force/<bool>
		if len(segments) < 4 {
			return map[string]any{"code": 400, "data": map[string]any{"error": "bad copy"}}
		}
		srcBucket, srcKey := decode(segments[1])
		dstBucket, dstKey := decode(segments[2])
		force := segments[3] == "true" || segments[3] == "1"
		source := f.object(srcBucket, srcKey)
		if source == nil {
			return map[string]any{"code": 612, "data": map[string]any{"error": "no such file or directory"}}
		}
		if f.object(dstBucket, dstKey) != nil && !force {
			return map[string]any{"code": 614, "data": map[string]any{"error": "file exists"}}
		}
		f.mu.Lock()
		if f.store[dstBucket] == nil {
			f.store[dstBucket] = map[string]*fakeObject{}
		}
		copied := *source
		f.store[dstBucket][dstKey] = &copied
		if segments[0] == "move" {
			delete(f.store[srcBucket], srcKey)
		}
		f.mu.Unlock()
		return map[string]any{"code": 200}
	}
	return map[string]any{"code": 400, "data": map[string]any{"error": "unsupported operation"}}
}

// handleDownload serves GET /<key> from bucket-a; private buckets require a
// signed link. Range requests answer 206 with the requested slice.
func (f *fakeQiniu) handleDownload(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(r.URL.Path, "/")
	object := f.object("bucket-a", key)
	if object == nil {
		w.Header().Set("X-Reqid", "fake-reqid")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"not found"}`))
		return
	}
	f.mu.Lock()
	private := f.private["bucket-a"]
	f.mu.Unlock()
	if private && (r.URL.Query().Get("token") == "" || r.URL.Query().Get("e") == "") {
		w.Header().Set("X-Reqid", "fake-reqid")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"token required"}`))
		return
	}
	data := object.data
	status := http.StatusOK
	w.Header().Set("Content-Type", object.contentType)
	if byteRange := r.Header.Get("Range"); byteRange != "" {
		var start, end int
		if _, err := fmt.Sscanf(byteRange, "bytes=%d-%d", &start, &end); err == nil {
			if end >= len(data) {
				end = len(data) - 1
			}
			if start < len(data) && start <= end {
				data = data[start : end+1]
				status = http.StatusPartialContent
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(object.data)))
			}
		}
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

// recorded returns the most recent request matching method and an exact
// path or a path prefix, so repeated calls to one endpoint check the latest.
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
