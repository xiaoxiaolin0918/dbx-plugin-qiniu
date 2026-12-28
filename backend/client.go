package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/qiniu/go-sdk/v7/auth"
	"github.com/qiniu/go-sdk/v7/cdn"
	clientv1 "github.com/qiniu/go-sdk/v7/client"
	"github.com/qiniu/go-sdk/v7/storage"

	dbxpluginsdk "github.com/t8y2/dbx/plugins/sdk/go/dbx-plugin-sdk"
)

const (
	defaultRequestTimeout = 30 * time.Second
	minRequestTimeout     = time.Second
	maxRequestTimeout     = 300 * time.Second

	// maxInlineUploadBytes bounds content passed inline through a tool call;
	// larger content must be uploaded from a local path.
	maxInlineUploadBytes = 16 << 20
	// maxFileUploadBytes bounds a local file upload. Form upload is used, so
	// the ceiling stays well below the resumable-upload regime.
	maxFileUploadBytes = 512 << 20
	// maxPreviewBytes bounds the text returned by get_object without save_path.
	maxPreviewBytes = 1 << 20
	// maxBatchKeys bounds stat/delete batches per call.
	maxBatchKeys = 100
	// maxKeyBytes follows the Qiniu limit on the bucket:key scope.
	maxKeyBytes = 680

	errReadOnly = "Qiniu Kodo connection is read-only; write and delete tools are disabled"
)

var bucketNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{2,62}$`)

var regionIDs = map[string]bool{
	"auto": true, "z0": true, "z1": true, "z2": true, "cn-east-2": true, "na0": true, "as0": true,
}

type connectionConfig struct {
	id        string
	accessKey string
	secretKey string
	bucket    string
	regionID  string // "auto" or a Qiniu region id
	domain    string
	domainMap map[string]string // per-bucket overrides configured by hand
	timeout   time.Duration
	readOnly  bool
}

type qiniuClient struct {
	cfg        connectionConfig
	mac        *auth.Credentials
	storageCfg *storage.Config
	bm         *storage.BucketManager
	uploader   *storage.FormUploader
	cdnManager *cdn.CdnManager
	httpClient *http.Client

	regionMu       sync.Mutex
	regionByBucket map[string]*storage.Region

	privateMu       sync.Mutex
	privateByBucket map[string]bool

	domainsMu       sync.RWMutex
	domainsByBucket map[string][]storage.DomainInfo

	foldersMu    sync.Mutex
	foldersByDir map[string]folderCache

	workbenchMu    sync.RWMutex
	workbenchMap   map[string]string // hand-configured in the workbench, persisted plugin-side
}

// folderCache holds one completed folder walk for a directory level.
type folderCache struct {
	folders  []string // full keys with a trailing slash, sorted
	complete bool
	expires  time.Time
}

const folderCacheTTL = time.Minute

func parseConnectionConfig(values map[string]any) (connectionConfig, *dbxpluginsdk.PluginError) {
	connection, _ := values["connection"].(map[string]any)
	if connection == nil {
		return connectionConfig{}, invalidParams("Missing connection payload")
	}
	configuration := connectionConfig{
		id:       strings.TrimSpace(stringValue(connection["id"])),
		readOnly: boolValue(connection["read_only"]) || boolValue(connection["readOnly"]),
	}

	external, _ := connection["external_config"].(map[string]any)
	configuration.accessKey = trimInvisible(stringValue(connection["username"]))
	if configuration.accessKey == "" {
		configuration.accessKey = trimInvisible(stringValue(external["access_key"]))
	}

	secrets, _ := connection["connection_secrets"].(map[string]any)
	configuration.secretKey = stringValue(secrets["secret_key"])
	if configuration.secretKey == "" {
		configuration.secretKey = stringValue(connection["password"])
	}
	if configuration.secretKey == "null" {
		configuration.secretKey = ""
	}

	if configuration.id == "" {
		return connectionConfig{}, invalidParams("Missing connection id")
	}
	if configuration.accessKey == "" {
		return connectionConfig{}, invalidParams("Qiniu AccessKey is required")
	}
	if configuration.secretKey == "" {
		return connectionConfig{}, invalidParams("Qiniu SecretKey is required")
	}

	configuration.bucket = strings.ToLower(trimInvisible(stringValue(external["bucket"])))
	if configuration.bucket != "" && !bucketNamePattern.MatchString(configuration.bucket) {
		return connectionConfig{}, invalidParams("Qiniu bucket name must be 3-63 characters of letters, digits, - or _")
	}

	configuration.regionID = strings.ToLower(trimInvisible(stringValue(external["region"])))
	if configuration.regionID == "" {
		configuration.regionID = "auto"
	}
	if !regionIDs[configuration.regionID] {
		return connectionConfig{}, invalidParams("Qiniu region must be auto or one of z0, z1, z2, cn-east-2, na0, as0")
	}

	rawDomain := trimInvisible(stringValue(external["domain"]))
	configuration.domain = normalizeDomain(rawDomain)
	if rawDomain != "" && configuration.domain == "" {
		return connectionConfig{}, invalidParams("Access domain must be a host name such as cdn.example.com")
	}
	domainMap, mapError := parseDomainMap(stringValue(external["domain_map"]))
	if mapError != nil {
		return connectionConfig{}, invalidParams(mapError.Error())
	}
	configuration.domainMap = domainMap

	timeoutSeconds := int64(defaultRequestTimeout / time.Second)
	if rawSeconds, ok := int64Value(external["connect_timeout_secs"]); ok && rawSeconds > 0 {
		timeoutSeconds = rawSeconds
	}
	if timeoutSeconds < int64(minRequestTimeout/time.Second) {
		timeoutSeconds = int64(minRequestTimeout / time.Second)
	}
	if timeoutSeconds > int64(maxRequestTimeout/time.Second) {
		timeoutSeconds = int64(maxRequestTimeout / time.Second)
	}
	configuration.timeout = time.Duration(timeoutSeconds) * time.Second
	return configuration, nil
}

// normalizeDomain strips scheme and path from a user supplied access domain,
// keeping an explicit port. It returns "" when the input is not a plain host.
func normalizeDomain(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return ""
	}
	return strings.ToLower(parsed.Host)
}

// newClient is the constructor every connection path goes through. Tests
// swap it for one whose HTTP stack points at a fake Qiniu API.
var newClient = newQiniuClient

func newQiniuClient(configuration connectionConfig) *qiniuClient {
	mac := auth.New(configuration.accessKey, configuration.secretKey)
	storageCfg := storage.NewConfig()
	storageCfg.UseHTTPS = true
	if configuration.regionID != "auto" {
		if region, ok := storage.GetRegionByID(storage.RegionID(configuration.regionID)); ok {
			storageCfg.Region = &region
		}
	}
	// Management calls carry an overall timeout; uploads stream large bodies
	// and rely on the call context plus per-phase transport timeouts instead.
	httpClient := &http.Client{Timeout: configuration.timeout}
	uploadClient := &http.Client{Transport: &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: configuration.timeout,
		MaxIdleConnsPerHost:   4,
	}}
	client := &qiniuClient{
		cfg:             configuration,
		mac:             mac,
		storageCfg:      storageCfg,
		bm:              storage.NewBucketManagerEx(mac, storageCfg, &clientv1.Client{Client: httpClient}),
		uploader:        storage.NewFormUploaderEx(storageCfg, &clientv1.Client{Client: uploadClient}),
		cdnManager:      cdn.NewCdnManager(mac),
		httpClient:      httpClient,
		regionByBucket:  map[string]*storage.Region{},
		privateByBucket: map[string]bool{},
		domainsByBucket: map[string][]storage.DomainInfo{},
		foldersByDir:    map[string]folderCache{},
	}
	client.withWorkbenchMap(workbenchMapFor(configuration.id))
	return client
}

// runWithContext runs a context-free SDK call so the tool call still returns
// when the caller gives up; the goroutine finishes on its own afterwards.
func runWithContext[T any](ctx context.Context, call func() (T, error)) (T, error) {
	type outcome struct {
		value T
		err   error
	}
	done := make(chan outcome, 1)
	go func() {
		value, err := call()
		done <- outcome{value: value, err: err}
	}()
	select {
	case <-ctx.Done():
		var zero T
		return zero, fmt.Errorf("request cancelled: %w", ctx.Err())
	case result := <-done:
		return result.value, result.err
	}
}

func wrapCall(op string, err error) error {
	if err == nil {
		return nil
	}
	var info *clientv1.ErrorInfo
	if errors.As(err, &info) {
		detail := strings.TrimSpace(info.Err)
		if detail == "" {
			detail = strings.TrimSpace(info.ErrorCode)
		}
		message := fmt.Sprintf("%s: Qiniu returned HTTP %d", op, info.Code)
		if detail != "" {
			message += " (" + detail + ")"
		}
		if info.Reqid != "" {
			message += " [reqid " + info.Reqid + "]"
		}
		return errors.New(message)
	}
	return fmt.Errorf("%s: %w", op, err)
}

func (c *qiniuClient) requireWritable() error {
	if c.cfg.readOnly {
		return errors.New(errReadOnly)
	}
	return nil
}

// bucketOrDefault resolves the bucket for a call: an explicit argument wins,
// otherwise the connection's default bucket. The name is validated either way.
func (c *qiniuClient) bucketOrDefault(arg string) (string, error) {
	bucket := strings.TrimSpace(arg)
	if bucket == "" {
		bucket = c.cfg.bucket
	}
	if bucket == "" {
		return "", errors.New("bucket is required: pass bucket or set a default bucket on the connection")
	}
	return c.validateBucket(bucket)
}

// validateBucket normalizes and checks an explicit bucket name.
func (c *qiniuClient) validateBucket(arg string) (string, error) {
	bucket := strings.ToLower(strings.TrimSpace(arg))
	if bucket == "" {
		return "", errors.New("bucket is required")
	}
	if !bucketNamePattern.MatchString(bucket) {
		return "", errors.New("bucket name must be 3-63 characters of letters, digits, - or _")
	}
	return bucket, nil
}

// normalizeKey trims whitespace and checks Qiniu's limits. Leading slashes
// are preserved on purpose: some uploads double the slash and store keys
// like "/zhiyi-iipmes/x.jpg" — those objects must stay addressable.
func normalizeKey(raw string) (string, error) {
	key := strings.TrimSpace(raw)
	if key == "" {
		return "", errors.New("key is required")
	}
	if len(key) > maxKeyBytes {
		return "", fmt.Errorf("key is longer than %d bytes", maxKeyBytes)
	}
	if hasControlCharacters(key) {
		return "", errors.New("key contains control characters")
	}
	return key, nil
}

func (c *qiniuClient) regionFor(ctx context.Context, bucket string) (*storage.Region, error) {
	if c.storageCfg.Region != nil {
		return c.storageCfg.Region, nil
	}
	c.regionMu.Lock()
	cached := c.regionByBucket[bucket]
	c.regionMu.Unlock()
	if cached != nil {
		return cached, nil
	}
	region, err := runWithContext(ctx, func() (*storage.Region, error) {
		return storage.GetRegion(c.cfg.accessKey, bucket)
	})
	if err != nil {
		return nil, wrapCall("region lookup failed", err)
	}
	if region == nil {
		return nil, errors.New("region lookup returned no region for bucket " + bucket)
	}
	c.regionMu.Lock()
	c.regionByBucket[bucket] = region
	c.regionMu.Unlock()
	return region, nil
}

// regionIDOf reports the region id for a resolved region by matching its rs
// host against the SDK's built-in regions; unknown regions fall back to the
// host itself so the caller can still show something meaningful.
func regionIDOf(region *storage.Region) string {
	if region == nil {
		return ""
	}
	for _, id := range []storage.RegionID{storage.RIDHuadong, storage.RIDHuadongZheJiang2, storage.RIDHuabei, storage.RIDHuanan, storage.RIDNorthAmerica, storage.RIDSingapore} {
		if known, ok := storage.GetRegionByID(id); ok && known.RsHost == region.RsHost {
			return string(id)
		}
	}
	return region.RsHost
}

func (c *qiniuClient) bucketInfo(ctx context.Context, bucket string) (storage.BucketInfo, error) {
	info, err := runWithContext(ctx, func() (storage.BucketInfo, error) {
		return c.bm.GetBucketInfo(bucket)
	})
	return info, wrapCall("get bucket info failed", err)
}

// isPrivate reports whether the bucket needs signed download links. The
// answer is cached per bucket for the lifetime of the client.
func (c *qiniuClient) isPrivate(ctx context.Context, bucket string) (bool, error) {
	c.privateMu.Lock()
	cached, known := c.privateByBucket[bucket]
	c.privateMu.Unlock()
	if known {
		return cached, nil
	}
	info, err := c.bucketInfo(ctx, bucket)
	if err != nil {
		return false, err
	}
	private := info.Private == 1
	c.privateMu.Lock()
	c.privateByBucket[bucket] = private
	c.privateMu.Unlock()
	return private, nil
}

func (c *qiniuClient) bucketDomains(ctx context.Context, bucket string) ([]storage.DomainInfo, error) {
	c.domainsMu.RLock()
	cached, known := c.domainsByBucket[bucket]
	c.domainsMu.RUnlock()
	if known {
		return cached, nil
	}
	domains, err := runWithContext(ctx, func() ([]storage.DomainInfo, error) {
		return c.listBucketDomains(ctx, bucket)
	})
	if err != nil {
		return nil, wrapCall("list bucket domains failed", err)
	}
	c.domainsMu.Lock()
	c.domainsByBucket[bucket] = domains
	c.domainsMu.Unlock()
	return domains, nil
}

// listPrefixFolders walks one directory level to the end (delimiter
// listing) and returns every direct subfolder as a full key with a
// trailing slash. Folders and files interleave in key order, so on
// file-heavy levels the folders can sit beyond the workbench's page;
// the workbench fetches the complete folder list separately and merges
// it. The walk is capped and cached briefly so huge levels and page
// flips stay cheap; complete reports whether the walk finished.
func (c *qiniuClient) listPrefixFolders(ctx context.Context, bucket, prefix string) ([]string, bool, error) {
	cacheKey := bucket + "\n" + prefix
	c.foldersMu.Lock()
	cached, ok := c.foldersByDir[cacheKey]
	c.foldersMu.Unlock()
	if ok && time.Now().Before(cached.expires) {
		return cached.folders, cached.complete, nil
	}
	const (
		folderWalkLimit = 1000
		folderWalkCap   = 200000 // entries scanned across pages
	)
	folders := []string{}
	complete := true
	marker := ""
	scanned := 0
	var walkErr error
	for {
		result, err := c.listObjects(ctx, bucket, prefix, "/", marker, folderWalkLimit)
		if err != nil {
			walkErr = err
			complete = false
			break
		}
		folders = append(folders, result.CommonPrefixes...)
		scanned += len(result.CommonPrefixes) + len(result.Items)
		marker = result.Marker
		if marker == "" {
			break
		}
		if scanned >= folderWalkCap {
			complete = false
			break
		}
	}
	if walkErr != nil {
		return nil, false, walkErr
	}
	sort.Strings(folders)
	c.foldersMu.Lock()
	c.foldersByDir[cacheKey] = folderCache{folders: folders, complete: complete, expires: time.Now().Add(folderCacheTTL)}
	c.foldersMu.Unlock()
	return folders, complete, nil
}

// invalidateFolders drops the cached folder walk for one level so a
// just-applied mutation shows up on the next refresh.
func (c *qiniuClient) invalidateFolders(bucket, prefix string) {
	c.foldersMu.Lock()
	delete(c.foldersByDir, bucket+"\n"+prefix)
	c.foldersMu.Unlock()
}

// parentPrefix returns the directory level a key lives in: "a/b/c.jpg"
// and "a/b/" both live in "a/", a root-level key lives in "".
func parentPrefix(key string) string {
	trimmed := strings.TrimSuffix(key, "/")
	index := strings.LastIndex(trimmed, "/")
	if index < 0 {
		return ""
	}
	return trimmed[:index+1]
}

// listBucketDomains calls GET /v3/domains with a QBox management token.
// The SDK's domain listing signs the same endpoint with a Qiniu token,
// which the UC service rejects with 401 bad token, so this endpoint is
// signed here the way the CDN package signs its management calls.
func (c *qiniuClient) listBucketDomains(ctx context.Context, bucket string) ([]storage.DomainInfo, error) {
	endpoint := "https://uc.qiniuapi.com/v3/domains?bucket=" + url.QueryEscape(bucket)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	token, err := c.mac.SignRequest(request)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "QBox "+token)
	response, err := c.httpClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Qiniu returned HTTP %d %s", response.StatusCode, firstLine(string(body)))
	}
	var payload []struct {
		Domain string `json:"domain"`
		Tbl    string `json:"tbl"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("domain list is not valid JSON: %w", err)
	}
	infos := make([]storage.DomainInfo, 0, len(payload))
	for _, entry := range payload {
		infos = append(infos, storage.DomainInfo{Domain: entry.Domain, Tbl: entry.Tbl})
	}
	return infos, nil
}

// parseDomainMap reads the hand-configured "bucket=domain" list. Entries
// are separated by ; or newlines, the pair separator may be = or :, and
// invalid entries are reported instead of silently dropped.
func parseDomainMap(raw string) (map[string]string, error) {
	result := map[string]string{}
	for index, part := range strings.FieldsFunc(raw, func(r rune) bool { return r == ';' || r == '\n' || r == '\r' || r == ',' }) {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, domain, found := strings.Cut(part, "=")
		if !found {
			name, domain, found = strings.Cut(part, ":")
		}
		if !found {
			return nil, fmt.Errorf("domain map entry %d must be bucket=domain: %q", index+1, part)
		}
		name = strings.ToLower(strings.Trim(strings.TrimSpace(name), `"'`))
		domain = normalizeDomain(strings.Trim(strings.TrimSpace(domain), `"'`))
		if name == "" || domain == "" {
			return nil, fmt.Errorf("domain map entry %d must be bucket=domain with a host name: %q", index+1, part)
		}
		if !bucketNamePattern.MatchString(name) {
			return nil, fmt.Errorf("domain map entry %d names an invalid bucket: %q", index+1, part)
		}
		result[name] = domain
	}
	return result, nil
}

// resolveDomain picks the access domain for one bucket. Domains belong to
// buckets, not connections: an explicit argument wins, then the hand
// configured map, then the connection's domain on its default bucket,
// then the first domain bound to the bucket, and finally the connection's
// domain as a global fallback for keys whose domain listing is denied.
func (c *qiniuClient) resolveDomain(ctx context.Context, bucket, explicit string) (string, error) {
	explicit = strings.TrimSpace(explicit)
	if explicit != "" {
		domain := normalizeDomain(explicit)
		if domain == "" {
			return "", fmt.Errorf("domain must be a host name such as cdn.example.com")
		}
		return domain, nil
	}
	// The workbench's hand-configured map wins over everything automatic:
	// it is persisted plugin-side so MCP/AI tools resolve identically.
	if mapped, ok := c.workbenchDomain(bucket); ok && mapped != "" {
		return mapped, nil
	}
	if mapped, ok := c.cfg.domainMap[bucket]; ok {
		return mapped, nil
	}
	if bucket == c.cfg.bucket && c.cfg.domain != "" {
		return c.cfg.domain, nil
	}
	if domains, err := c.bucketDomains(ctx, bucket); err == nil {
		for _, info := range domains {
			if info.Domain != "" {
				return info.Domain, nil
			}
		}
	}
	// No last-resort fallback to the connection domain for other buckets:
	// that domain serves the connection's own bucket and produces
	// misleading 404s on every access (seen live: iipcloud-zhiyi's CDN
	// answering for iipcloud-zhiyi-test objects). Callers handle "" as
	// origin download or a clear "no bound domain" error instead.
	return "", nil
}

func (c *qiniuClient) bucketQuota(ctx context.Context, bucket string) (storage.BucketQuota, error) {
	quota, err := runWithContext(ctx, func() (storage.BucketQuota, error) {
		return c.bm.GetBucketQuota(bucket)
	})
	return quota, wrapCall("get bucket quota failed", err)
}

func (c *qiniuClient) listBuckets(ctx context.Context, prefix string) ([]string, error) {
	buckets, err := runWithContext(ctx, func() ([]string, error) {
		return c.bm.Buckets(false)
	})
	if err != nil {
		return nil, wrapCall("list buckets failed", err)
	}
	filtered := buckets[:0]
	for _, bucket := range buckets {
		if prefix == "" || strings.HasPrefix(strings.ToLower(bucket), strings.ToLower(prefix)) {
			filtered = append(filtered, bucket)
		}
	}
	sort.Strings(filtered)
	return filtered, nil
}

// publicURL builds an https download URL with the key escaped as one path.
func publicURL(domain string, key string, rawQuery string) string {
	link := url.URL{Scheme: "https", Host: domain, Path: key}
	if rawQuery != "" {
		link.RawQuery = rawQuery
	}
	return link.String()
}

// privateURL signs a download link the way Qiniu expects: the deadline is
// appended to the URL, that URL is HMAC-signed and the token is added last.
func (c *qiniuClient) privateURL(domain string, key string, rawQuery string, deadline int64) string {
	link := publicURL(domain, key, rawQuery)
	separator := "?"
	if strings.Contains(link, "?") {
		separator = "&"
	}
	urlToSign := fmt.Sprintf("%s%se=%d", link, separator, deadline)
	return urlToSign + "&token=" + c.mac.Sign([]byte(urlToSign))
}

// checkConnection verifies the credentials and, when a default bucket is set,
// access to that bucket. It returns the summary shown by the connection test.
func (c *qiniuClient) checkConnection(ctx context.Context) (map[string]any, error) {
	summary := map[string]any{
		"bucket":   c.cfg.bucket,
		"region":   c.cfg.regionID,
		"domain":   c.cfg.domain,
		"readOnly": c.cfg.readOnly,
	}
	if c.cfg.bucket != "" {
		info, err := c.bucketInfo(ctx, c.cfg.bucket)
		if err != nil {
			return nil, err
		}
		region, err := c.regionFor(ctx, c.cfg.bucket)
		if err != nil {
			return nil, err
		}
		summary["region"] = regionIDOf(region)
		summary["private"] = info.Private == 1
		return summary, nil
	}
	buckets, err := c.listBuckets(ctx, "")
	if err != nil {
		return nil, err
	}
	summary["bucketCount"] = len(buckets)
	return summary, nil
}

// openObject returns a reader for the object content. Without a domain the
// SDK downloads through the source-site endpoint; with a domain the request
// goes to that host and is signed when the bucket is private.
func (c *qiniuClient) openObject(ctx context.Context, bucket, key, domain, byteRange string) (io.ReadCloser, string, int64, error) {
	if domain == "" {
		output, err := runWithContext(ctx, func() (*storage.GetObjectOutput, error) {
			return c.bm.Get(bucket, key, &storage.GetObjectInput{Context: ctx, Range: byteRange})
		})
		if err != nil {
			return nil, "", 0, wrapCall("download failed", err)
		}
		return output.Body, output.ContentType, output.ContentLength, nil
	}
	link := publicURL(domain, key, "")
	private, err := c.isPrivate(ctx, bucket)
	if err != nil {
		return nil, "", 0, err
	}
	if private {
		link = c.privateURL(domain, key, "", time.Now().Add(10*time.Minute).Unix())
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, "", 0, err
	}
	if byteRange != "" {
		request.Header.Set("Range", byteRange)
	}
	response, err := c.httpClient.Do(request)
	if err != nil {
		return nil, "", 0, wrapCall("download failed", err)
	}
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusPartialContent {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		response.Body.Close()
		return nil, "", 0, fmt.Errorf("download failed: HTTP %d %s", response.StatusCode, firstLine(string(body)))
	}
	return response.Body, response.Header.Get("Content-Type"), response.ContentLength, nil
}

func firstLine(value string) string {
	value = strings.TrimSpace(value)
	if index := strings.IndexAny(value, "\r\n"); index >= 0 {
		value = value[:index]
	}
	return value
}
