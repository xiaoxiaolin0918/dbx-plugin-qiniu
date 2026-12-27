package main

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"
)

const (
	defaultLinkExpirySeconds = 3600
	maxLinkExpirySeconds     = 7 * 24 * 3600
	maxCDNEntries            = 100
)

// rawQueryPattern accepts Qiniu's style syntax (imageView2/2/w/200) and
// ordinary key=value pairs, but nothing that could break URL parsing.
var rawQueryPattern = regexp.MustCompile(`^[A-Za-z0-9_\-./&=%:+,~]*$`)

var imageFormats = map[string]bool{"jpg": true, "jpeg": true, "png": true, "webp": true, "gif": true, "avif": true}

// ---- tool definitions ----

func shareToolDefinitions() []toolMeta {
	return []toolMeta{
		tool("sign_private_url", "share", accessRead,
			"为私有空间的七牛 Kodo 对象生成带签名的下载链接（Qiniu 私有链接 token）。domain 为空间绑定的访问域名；expires_secs 为有效期（默认 3600 秒，最长 7 天）；query 可附加处理参数，如 imageMogr2/thumbnail/200x 或 图片样式分隔符形式。也可用于公开空间，结果同样可访问。",
			inputSchema([]string{"key"},
				prop{"connectionId", connectionProperty()},
				prop{"domain", strProp("访问域名（主机名）。留空使用连接的访问域名。")},
				prop{"key", strProp("对象 key。")},
				prop{"expires_secs", intProperty("链接有效期（秒）。", 60, maxLinkExpirySeconds, defaultLinkExpirySeconds)},
				prop{"query", strProp("可选，附加在链接上的处理参数，如 imageMogr2/thumbnail/200x。")},
			)),
		tool("build_image_url", "share", accessRead,
			"生成七牛图片处理链接（imageView2）：按宽高缩放并可选转换格式。domain 为访问域名；mode 为 imageView2 的缩放模式 0-5（默认 2：限定最长边）；width/height 为目标像素；format 可选 jpg/png/webp/gif。私有空间传 sign=true 生成带签名的链接。",
			inputSchema([]string{"key"},
				prop{"connectionId", connectionProperty()},
				prop{"domain", strProp("访问域名（主机名）。留空使用连接的访问域名。")},
				prop{"key", strProp("对象 key。")},
				prop{"width", intProperty("目标宽度（像素），0 或省略表示不限。", 0, 100000, 0)},
				prop{"height", intProperty("目标高度（像素），0 或省略表示不限。", 0, 100000, 0)},
				prop{"mode", intProperty("imageView2 缩放模式 0-5。", 0, 5, 2)},
				prop{"format", strProp("可选，输出格式：jpg、png、webp、gif。")},
				prop{"sign", boolProperty("是否生成私有空间签名链接，默认 false。", false)},
				prop{"expires_secs", intProperty("签名链接的有效期（秒），仅 sign=true 时生效。", 60, maxLinkExpirySeconds, defaultLinkExpirySeconds)},
			)),
	}
}

func bucketToolDefinitions() []toolMeta {
	return []toolMeta{
		tool("get_bucket_info", "bucket", accessRead,
			"读取七牛 Kodo 空间信息：所在区域、是否私有、原图保护、referer 防盗链模式、空间绑定的域名列表以及容量配额。",
			inputSchema(nil,
				prop{"connectionId", connectionProperty()},
				prop{"bucket", strProp("空间名称。留空使用连接的默认空间。")},
			)),
		tool("list_buckets", "bucket", accessRead,
			"列出当前密钥可访问的七牛 Kodo 空间名称，可按前缀过滤。",
			inputSchema(nil,
				prop{"connectionId", connectionProperty()},
				prop{"prefix", strProp("只返回以该前缀开头的空间。")},
			)),
	}
}

func cdnToolDefinitions() []toolMeta {
	return []toolMeta{
		tool("refresh_urls", "cdn", accessWrite,
			"刷新七牛 CDN 缓存，让修改后的源站资源立即生效。urls 为完整文件地址，dirs 为目录地址（以 / 结尾）；至少提供一项，各最多 100 条，必须是 http(s) 地址。需要非只读连接。",
			inputSchema(nil,
				prop{"connectionId", connectionProperty()},
				prop{"urls", stringArrayProperty("要刷新的完整 URL 列表。", maxCDNEntries)},
				prop{"dirs", stringArrayProperty("要刷新的目录 URL 列表（以 / 结尾）。", maxCDNEntries)},
			)),
		tool("prefetch_urls", "cdn", accessWrite,
			"七牛 CDN 预取：提前把源站资源缓存到边缘节点。urls 最多 100 条，必须是 http(s) 地址。需要非只读连接。",
			inputSchema([]string{"urls"},
				prop{"connectionId", connectionProperty()},
				prop{"urls", stringArrayProperty("要预取的完整 URL 列表。", maxCDNEntries)},
			)),
	}
}

// ---- argument helpers ----

func argExpiry(args map[string]any) (int64, error) {
	seconds, err := argInt(args, "expires_secs", defaultLinkExpirySeconds, 60, maxLinkExpirySeconds)
	if err != nil {
		return 0, err
	}
	return time.Now().Add(time.Duration(seconds) * time.Second).Unix(), nil
}

func argRawQuery(args map[string]any) (string, error) {
	query, pluginError := trimmedStringParam(args, "query", 2048, "query")
	if pluginError != nil {
		return "", fmt.Errorf("%s", pluginError.Message)
	}
	if query == "" {
		return "", nil
	}
	if !rawQueryPattern.MatchString(query) {
		return "", fmt.Errorf("query contains unsupported characters")
	}
	return query, nil
}

func argHTTPURLs(args map[string]any, name string) ([]string, error) {
	raw, pluginError := stringListParam(args, name, maxCDNEntries, 4096, name)
	if pluginError != nil {
		return nil, fmt.Errorf("%s", pluginError.Message)
	}
	result := make([]string, 0, len(raw))
	for index, entry := range raw {
		normalized, err := validateHTTPURL(entry, fmt.Sprintf("%s item %d", name, index+1))
		if err != nil {
			return nil, err
		}
		result = append(result, normalized)
	}
	return result, nil
}

// ---- handlers ----

func mcpSignPrivateURL(ctx context.Context, client *qiniuClient, args map[string]any) map[string]any {
	domain, err := argDomain(client, args, true)
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	key, err := argKey(args, "key", "key")
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	query, err := argRawQuery(args)
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	deadline, err := argExpiry(args)
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	link := client.privateURL(domain, key, query, deadline)
	return mcpTextResult(fmt.Sprintf("private URL (expires %s):\n%s\n", time.Unix(deadline, 0).UTC().Format(time.RFC3339), link))
}

func mcpBuildImageURL(ctx context.Context, client *qiniuClient, args map[string]any) map[string]any {
	domain, err := argDomain(client, args, true)
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	key, err := argKey(args, "key", "key")
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	mode, err := argInt(args, "mode", 2, 0, 5)
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	width, err := argInt(args, "width", 0, 0, 100000)
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	height, err := argInt(args, "height", 0, 0, 100000)
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	if width == 0 && height == 0 {
		return mcpErrorResult("provide width or height")
	}
	format := strings.ToLower(strings.TrimSpace(stringValue(args["format"])))
	if format == "jpeg" {
		format = "jpg"
	}
	if format != "" && !imageFormats[format] {
		return mcpErrorResult("format must be one of jpg, png, webp, gif")
	}
	sign, err := argBool(args, "sign", false)
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	segments := []string{fmt.Sprintf("imageView2/%d", mode)}
	if width > 0 {
		segments = append(segments, fmt.Sprintf("w/%d", width))
	}
	if height > 0 {
		segments = append(segments, fmt.Sprintf("h/%d", height))
	}
	if format != "" {
		segments = append(segments, "format/"+format)
	}
	query := strings.Join(segments, "/")
	if sign {
		deadline, err := argExpiry(args)
		if err != nil {
			return mcpErrorResult(err.Error())
		}
		return mcpTextResult(fmt.Sprintf("signed image URL (expires %s):\n%s\n", time.Unix(deadline, 0).UTC().Format(time.RFC3339), client.privateURL(domain, key, query, deadline)))
	}
	return mcpTextResult("image URL:\n" + publicURL(domain, key, query) + "\n")
}

func mcpGetBucketInfo(ctx context.Context, client *qiniuClient, args map[string]any) map[string]any {
	bucket, err := argBucket(client, args)
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	info, err := client.bucketInfo(ctx, bucket)
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	region, err := client.regionFor(ctx, bucket)
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	private := info.Private == 1
	lines := []string{
		fmt.Sprintf("bucket:      %s", bucket),
		fmt.Sprintf("region:      %s", regionIDOf(region)),
		fmt.Sprintf("private:     %t", private),
		fmt.Sprintf("protected:   %t (原图保护)", info.Protected == 1),
		fmt.Sprintf("indexPage:   %t", info.NoIndexPage == 0),
		fmt.Sprintf("maxAge:      %d seconds", info.MaxAge),
		fmt.Sprintf("antiLeech:   %s", antiLeechName(info.AntiLeechMode)),
	}
	domains, err := client.bucketDomains(ctx, bucket)
	if err != nil {
		lines = append(lines, "domains:     (unavailable: "+err.Error()+")")
	} else if len(domains) == 0 {
		lines = append(lines, "domains:     (none)")
	} else {
		for _, domain := range domains {
			lines = append(lines, "domain:      "+domain.Domain)
		}
	}
	quota, err := client.bucketQuota(ctx, bucket)
	if err == nil {
		lines = append(lines, fmt.Sprintf("quota:       size=%s count=%d", formatQuotaSize(quota.Size), quota.Count))
	}
	return mcpTextResult(strings.Join(lines, "\n") + "\n")
}

func antiLeechName(mode int) string {
	switch mode {
	case 1:
		return "referer whitelist"
	case 2:
		return "referer blacklist"
	default:
		return "off"
	}
}

// formatQuotaSize renders a quota in bytes; 0 means unset and -1 unlimited.
func formatQuotaSize(size int64) string {
	switch {
	case size == 0:
		return "default"
	case size < 0:
		return "unlimited"
	default:
		return formatSize(size)
	}
}

func mcpListBuckets(ctx context.Context, client *qiniuClient, args map[string]any) map[string]any {
	prefix, pluginError := trimmedStringParam(args, "prefix", 256, "prefix")
	if pluginError != nil {
		return mcpErrorResult(pluginError.Message)
	}
	buckets, err := client.listBuckets(ctx, prefix)
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	if len(buckets) == 0 {
		return mcpTextResult("No Qiniu Kodo buckets are visible to this key.\n")
	}
	return mcpTextResult(fmt.Sprintf("Qiniu Kodo buckets (%d):\n%s\n", len(buckets), strings.Join(buckets, "\n")))
}

func mcpRefreshURLs(ctx context.Context, client *qiniuClient, args map[string]any) map[string]any {
	urls, err := argHTTPURLs(args, "urls")
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	dirs, err := argHTTPURLs(args, "dirs")
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	if len(urls) == 0 && len(dirs) == 0 {
		return mcpErrorResult("provide at least one of urls or dirs")
	}
	for index, dir := range dirs {
		if !strings.HasSuffix(dir, "/") {
			dirs[index] = dir + "/"
		}
	}
	if err := client.requireWritable(); err != nil {
		return mcpErrorResult(err.Error())
	}
	result, err := client.refreshURLs(ctx, urls, dirs)
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	lines := []string{
		fmt.Sprintf("Qiniu CDN refresh accepted (requestId %s)", result.RequestID),
		fmt.Sprintf("url quota left today: %d/%d", result.URLSurplusDay, result.URLQuotaDay),
		fmt.Sprintf("dir quota left today: %d/%d", result.DirSurplusDay, result.DirQuotaDay),
	}
	for _, invalid := range result.InvalidUrls {
		lines = append(lines, "invalid url: "+invalid)
	}
	for _, invalid := range result.InvalidDirs {
		lines = append(lines, "invalid dir: "+invalid)
	}
	return mcpTextResult(strings.Join(lines, "\n") + "\n")
}

func mcpPrefetchURLs(ctx context.Context, client *qiniuClient, args map[string]any) map[string]any {
	urls, err := argHTTPURLs(args, "urls")
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	if len(urls) == 0 {
		return mcpErrorResult("urls is required")
	}
	if err := client.requireWritable(); err != nil {
		return mcpErrorResult(err.Error())
	}
	result, err := client.prefetchURLs(ctx, urls)
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	lines := []string{
		fmt.Sprintf("Qiniu CDN prefetch accepted (requestId %s)", result.RequestID),
		fmt.Sprintf("prefetch quota left today: %d/%d", result.SurplusDay, result.QuotaDay),
	}
	for _, invalid := range result.InvalidUrls {
		lines = append(lines, "invalid url: "+invalid)
	}
	return mcpTextResult(strings.Join(lines, "\n") + "\n")
}
