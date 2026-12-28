package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/qiniu/go-sdk/v7/storage"
)

// ---- argument helpers shared by all tool handlers ----

func argBucket(client *qiniuClient, args map[string]any) (string, error) {
	return client.bucketOrDefault(stringValue(args["bucket"]))
}

func argKey(args map[string]any, name, label string) (string, error) {
	raw, ok := args[name].(string)
	if !ok && args[name] != nil {
		return "", fmt.Errorf("%s must be a string", label)
	}
	key, err := normalizeKey(raw)
	if err != nil {
		return "", fmt.Errorf("%s: %w", label, err)
	}
	return key, nil
}

// newObjectKey is argKey for uploads: new objects get their leading
// slashes stripped so a sloppy AI call cannot recreate the doubled-slash
// keys this plugin otherwise manages.
func newObjectKey(args map[string]any, name, label string) (string, error) {
	key, err := argKey(args, name, label)
	if err != nil {
		return "", err
	}
	return strings.TrimLeft(key, "/"), nil
}

func argKeys(args map[string]any, name string) ([]string, error) {
	keys, pluginError := stringListParam(args, name, maxBatchKeys, maxKeyBytes, name)
	if pluginError != nil {
		return nil, errors.New(pluginError.Message)
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("%s is required: pass one key or an array of keys", name)
	}
	normalized := make([]string, 0, len(keys))
	for index, key := range keys {
		value, err := normalizeKey(key)
		if err != nil {
			return nil, fmt.Errorf("%s item %d: %w", name, index+1, err)
		}
		normalized = append(normalized, value)
	}
	return normalized, nil
}

func argInt(args map[string]any, key string, fallback, minimum, maximum int) (int, error) {
	raw, exists := args[key]
	if !exists || raw == nil || raw == "" {
		return fallback, nil
	}
	value, ok := int64Value(raw)
	if !ok {
		return 0, fmt.Errorf("%s must be an integer", key)
	}
	if int(value) < minimum || int(value) > maximum {
		return 0, fmt.Errorf("%s must be between %d and %d", key, minimum, maximum)
	}
	return int(value), nil
}

func argBool(args map[string]any, key string, fallback bool) (bool, error) {
	raw, exists := args[key]
	if !exists || raw == nil {
		return fallback, nil
	}
	value, ok := raw.(bool)
	if !ok {
		return false, fmt.Errorf("%s must be a boolean", key)
	}
	return value, nil
}

// argDomain resolves the access domain for the share tools, which carry no
// bucket: an explicit argument wins over the connection's configured
// domain. An invalid explicit value is an error.
func argDomain(client *qiniuClient, args map[string]any, required bool) (string, error) {
	raw := strings.TrimSpace(stringValue(args["domain"]))
	if raw == "" {
		if client.cfg.domain != "" {
			return client.cfg.domain, nil
		}
		if required {
			return "", errors.New("domain is required: pass the bucket's access domain or set one on the connection")
		}
		return "", nil
	}
	domain := normalizeDomain(raw)
	if domain == "" {
		return "", errors.New("domain must be a host name such as cdn.example.com")
	}
	return domain, nil
}

// ---- formatting helpers ----

func formatSize(bytes int64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}
	value := float64(bytes)
	units := []string{"KiB", "MiB", "GiB", "TiB", "PiB"}
	for _, name := range units {
		value /= unit
		if value < unit {
			return fmt.Sprintf("%.2f %s", value, name)
		}
	}
	return fmt.Sprintf("%.2f EiB", value/unit)
}

// formatPutTime renders Qiniu's 100-nanosecond timestamps as RFC 3339 in UTC.
func formatPutTime(putTime int64) string {
	if putTime <= 0 {
		return ""
	}
	return time.Unix(putTime/1e7, 0).UTC().Format(time.RFC3339)
}

func storageTypeName(code int) string {
	switch code {
	case 1:
		return "低频存储"
	case 2:
		return "归档存储"
	case 3:
		return "深度归档"
	case 4:
		return "归档直读"
	default:
		return "标准存储"
	}
}

func statusName(status int) string {
	if status == 1 {
		return "disabled"
	}
	return "enabled"
}

func describeObject(key string, fsize int64, mimeType, hash, md5 string, putTime int64, storageType, status int) string {
	lines := []string{
		fmt.Sprintf("key:      %s", key),
		fmt.Sprintf("size:     %s (%d bytes)", formatSize(fsize), fsize),
	}
	if mimeType != "" {
		lines = append(lines, fmt.Sprintf("mimeType: %s", mimeType))
	}
	if hash != "" {
		lines = append(lines, fmt.Sprintf("hash:     %s", hash))
	}
	if md5 != "" {
		lines = append(lines, fmt.Sprintf("md5:      %s", md5))
	}
	if putTime > 0 {
		lines = append(lines, fmt.Sprintf("putTime:  %s", formatPutTime(putTime)))
	}
	lines = append(lines, fmt.Sprintf("type:     %s", storageTypeName(storageType)))
	lines = append(lines, fmt.Sprintf("status:   %s", statusName(status)))
	return strings.Join(lines, "\n")
}

func objectsHeader(bucket, prefix string, objects, directories int) string {
	count := fmt.Sprintf("%d objects, %d directories", objects, directories)
	if prefix == "" {
		return fmt.Sprintf("Qiniu Kodo bucket %q, %s", bucket, count)
	}
	return fmt.Sprintf("Qiniu Kodo bucket %q, prefix %q, %s", bucket, prefix, count)
}

// ---- tool definitions ----

func objectToolDefinitions() []toolMeta {
	return []toolMeta{
		tool("list_objects", "objects", accessRead,
			"列举七牛 Kodo 空间中的对象。返回每个对象的 key、大小、MIME 类型、上传时间与状态；结果按 key 升序分页，返回的 marker 可作为下一次调用的 marker 继续列举。默认递归列出前缀下的全部对象；设置 delimiter（如 /）时只列出前缀目录下一层。",
			inputSchema(nil,
				prop{"connectionId", connectionProperty()},
				prop{"bucket", strProp("空间名称。留空使用连接的默认空间。")},
				prop{"prefix", strProp("只列举以该前缀开头的对象。")},
				prop{"delimiter", strProp("目录分隔符，常用 /。设置后按目录分组，不递归子目录。")},
				prop{"marker", strProp("上一次返回的 marker，用于继续列举。")},
				prop{"limit", intProperty("单次最多返回的对象数。", 1, 1000, 100)},
			)),
		tool("stat_objects", "objects", accessRead,
			"查询七牛 Kodo 对象的元数据：大小、MIME 类型、hash、md5、上传时间、存储类型与状态。最多一次查询 100 个 key，逐个返回结果；不存在的 key 会标注 612。",
			inputSchema([]string{"keys"},
				prop{"connectionId", connectionProperty()},
				prop{"bucket", strProp("空间名称。留空使用连接的默认空间。")},
				prop{"keys", stringArrayProperty("要查询的对象 key 列表（1-100 个）。", maxBatchKeys)},
			)),
		tool("get_object", "objects", accessRead,
			"读取七牛 Kodo 对象内容。默认返回文本预览（UTF-8 文本，最多 max_bytes 字节，默认 64 KiB）；二进制内容只返回前 64 字节的十六进制。传入 save_path 时把完整对象下载到本地绝对路径（已存在需传 overwrite=true），返回大小与 sha256。",
			inputSchema([]string{"key"},
				prop{"connectionId", connectionProperty()},
				prop{"bucket", strProp("空间名称。留空使用连接的默认空间。")},
				prop{"key", strProp("对象 key。")},
				prop{"domain", strProp("可选，访问域名（主机名）。留空使用连接的访问域名；都没有时通过源站下载。")},
				prop{"max_bytes", intProperty("文本预览最多读取的字节数。", 1, maxPreviewBytes, 65536)},
				prop{"save_path", strProp("可选，本地绝对路径；传入时下载完整对象到该文件。")},
				prop{"overwrite", boolProperty("save_path 已存在时是否覆盖，默认 false。", false)},
			)),
		tool("upload_object", "objects", accessWrite,
			"上传内容到七牛 Kodo。二选一提供 local_path（本地绝对路径，表单上传，≤512 MiB）或 content（内联文本，≤16 MiB）。默认不覆盖已存在的对象（返回提示时传 overwrite=true）。需要非只读连接。",
			inputSchema([]string{"key"},
				prop{"connectionId", connectionProperty()},
				prop{"bucket", strProp("空间名称。留空使用连接的默认空间。")},
				prop{"key", strProp("对象 key，不以 / 开头。")},
				prop{"local_path", strProp("本地文件的绝对路径。")},
				prop{"content", strProp("内联文本内容，与 local_path 二选一。")},
				prop{"mime", strProp("可选，Content-Type。留空时本地文件按扩展名推断，内联内容按内容嗅探。")},
				prop{"overwrite", boolProperty("对象已存在时是否覆盖，默认 false。", false)},
			)),
		tool("fetch_url", "objects", accessWrite,
			"让七牛从指定 URL 抓取文件并保存到空间（fetch）。url 必须是公网可访问的 http(s) 地址；key 可省略，由七牛按 URL 生成。需要非只读连接。",
			inputSchema([]string{"url"},
				prop{"connectionId", connectionProperty()},
				prop{"url", strProp("要抓取的公网 http(s) 地址。")},
				prop{"bucket", strProp("空间名称。留空使用连接的默认空间。")},
				prop{"key", strProp("可选，保存的 key；留空由七牛按 URL 生成。")},
			)),
		tool("copy_object", "objects", accessWrite,
			"复制七牛 Kodo 对象（可跨空间，需在同一区域）。目标已存在时默认报错，传 overwrite=true 覆盖。需要非只读连接。",
			inputSchema([]string{"source_key"},
				prop{"connectionId", connectionProperty()},
				prop{"source_bucket", strProp("源空间名称。留空使用连接的默认空间。")},
				prop{"source_key", strProp("源对象 key。")},
				prop{"dest_bucket", strProp("目标空间名称，默认与源空间相同。")},
				prop{"dest_key", strProp("目标对象 key，默认与源 key 相同。")},
				prop{"overwrite", boolProperty("目标已存在时是否覆盖，默认 false。", false)},
			)),
		tool("move_object", "objects", accessWrite,
			"移动/重命名七牛 Kodo 对象（可跨空间，需在同一区域）。目标已存在时默认报错，传 overwrite=true 覆盖。需要非只读连接。",
			inputSchema([]string{"source_key"},
				prop{"connectionId", connectionProperty()},
				prop{"source_bucket", strProp("源空间名称。留空使用连接的默认空间。")},
				prop{"source_key", strProp("源对象 key。")},
				prop{"dest_bucket", strProp("目标空间名称，默认与源空间相同。")},
				prop{"dest_key", strProp("目标对象 key，默认与源 key 相同。")},
				prop{"overwrite", boolProperty("目标已存在时是否覆盖，默认 false。", false)},
			)),
		tool("delete_objects", "objects", accessFull,
			"删除七牛 Kodo 对象（批量，最多 100 个 key）。破坏性操作且不可恢复：需要非只读连接，并且需要完全访问权限或宿主中的用户显式确认。",
			inputSchema([]string{"keys"},
				prop{"connectionId", connectionProperty()},
				prop{"bucket", strProp("空间名称。留空使用连接的默认空间。")},
				prop{"keys", stringArrayProperty("要删除的对象 key 列表（1-100 个）。", maxBatchKeys)},
			)),
	}
}

// ---- handlers ----

func mcpListObjects(ctx context.Context, client *qiniuClient, args map[string]any) map[string]any {
	bucket, err := argBucket(client, args)
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	prefix, pluginError := trimmedStringParam(args, "prefix", 1024, "prefix")
	if pluginError != nil {
		return mcpErrorResult(pluginError.Message)
	}
	prefix = strings.TrimPrefix(prefix, "/")
	delimiter, pluginError := trimmedStringParam(args, "delimiter", 8, "delimiter")
	if pluginError != nil {
		return mcpErrorResult(pluginError.Message)
	}
	marker, pluginError := trimmedStringParam(args, "marker", 1024, "marker")
	if pluginError != nil {
		return mcpErrorResult(pluginError.Message)
	}
	limit, err := argInt(args, "limit", 100, 1, 1000)
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	result, err := client.listObjects(ctx, bucket, prefix, delimiter, marker, limit)
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	var builder strings.Builder
	items := []storage.ListItem{}
	prefixes := []string{}
	if result != nil {
		items = result.Items
		prefixes = result.CommonPrefixes
	}
	header := objectsHeader(bucket, prefix, len(items), len(prefixes))
	if result != nil && result.Marker != "" {
		header += fmt.Sprintf(" (more available: call again with marker=%q)", result.Marker)
	}
	builder.WriteString(header + "\n")
	// With a delimiter the level's subfolders exist only as common
	// prefixes; without them an AI caller never sees the folders.
	if len(prefixes) > 0 {
		builder.WriteString("directory\n")
		for _, folder := range prefixes {
			builder.WriteString(folder + "\n")
		}
	}
	if len(items) == 0 {
		if len(prefixes) == 0 {
			builder.WriteString("(no objects)\n")
		}
		return mcpTextResult(builder.String())
	}
	builder.WriteString("key\tsize\tmimeType\tputTime\tstatus\n")
	for _, item := range items {
		status := statusName(item.Status)
		if item.Type != 0 {
			status += "/" + storageTypeName(item.Type)
		}
		builder.WriteString(fmt.Sprintf("%s\t%s\t%s\t%s\t%s\n", item.Key, formatSize(item.Fsize), item.MimeType, formatPutTime(item.PutTime), status))
	}
	return mcpTextResult(builder.String())
}

func mcpStatObjects(ctx context.Context, client *qiniuClient, args map[string]any) map[string]any {
	bucket, err := argBucket(client, args)
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	keys, err := argKeys(args, "keys")
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	results, err := client.statObjects(ctx, bucket, keys)
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	var builder strings.Builder
	builder.WriteString(fmt.Sprintf("Qiniu Kodo bucket %q, %d objects\n", bucket, len(keys)))
	for index, key := range keys {
		if index >= len(results) {
			builder.WriteString(fmt.Sprintf("%s\t(no result)\n", key))
			continue
		}
		entry := results[index]
		if entry.Code != 200 {
			builder.WriteString(fmt.Sprintf("%s\terror %d %s\n", key, entry.Code, entry.Data.Error))
			continue
		}
		builder.WriteString(describeObject(key, entry.Data.Fsize, entry.Data.MimeType, entry.Data.Hash, entry.Data.Md5, entry.Data.PutTime, entry.Data.Type, batchStatus(entry)) + "\n")
	}
	return mcpTextResult(builder.String())
}

// batchStatus unwraps the optional status pointer batch results carry.
func batchStatus(entry storage.BatchOpRet) int {
	if entry.Data.Status == nil {
		return 0
	}
	return *entry.Data.Status
}

func mcpGetObject(ctx context.Context, client *qiniuClient, args map[string]any) map[string]any {
	bucket, err := argBucket(client, args)
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	key, err := argKey(args, "key", "key")
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	domain, err := client.resolveDomain(ctx, bucket, stringValue(args["domain"]))
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	savePath := strings.TrimSpace(stringValue(args["save_path"]))
	if savePath != "" {
		return mcpSaveObject(ctx, client, bucket, key, domain, savePath, args)
	}
	maxBytes, err := argInt(args, "max_bytes", 65536, 1, maxPreviewBytes)
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	body, contentType, length, err := client.openObject(ctx, bucket, key, domain, fmt.Sprintf("bytes=0-%d", maxBytes-1))
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, int64(maxBytes)))
	if err != nil {
		return mcpErrorResult("read object failed: " + err.Error())
	}
	var builder strings.Builder
	builder.WriteString(fmt.Sprintf("Qiniu Kodo %s/%s mimeType=%s", bucket, key, contentTypeOrGuess(contentType, data)))
	if length >= 0 {
		builder.WriteString(fmt.Sprintf(" length=%s", formatSize(length)))
	}
	if len(data) == int(maxBytes) {
		builder.WriteString(fmt.Sprintf(" (showing first %s)", formatSize(int64(len(data)))))
	}
	return mcpTextResult(builder.String() + "\n" + renderPreview(data))
}

func contentTypeOrGuess(contentType string, data []byte) string {
	if contentType != "" {
		return contentType
	}
	return http.DetectContentType(data)
}

func renderPreview(data []byte) string {
	if len(data) == 0 {
		return "(empty object)\n"
	}
	if !utf8.Valid(data) {
		return fmt.Sprintf("(binary content; first 64 bytes hex: %x)\n", data[:min(len(data), 64)])
	}
	text := string(data)
	if truncated, _ := truncateUTF8(text, 32768); truncated != text {
		return truncated + "\n… (truncated at 32 KiB)\n"
	}
	return text
}

func mcpSaveObject(ctx context.Context, client *qiniuClient, bucket, key, domain, savePath string, args map[string]any) map[string]any {
	overwrite, err := argBool(args, "overwrite", false)
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	path, err := resolveLocalWritePath(savePath, overwrite)
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	body, contentType, _, err := client.openObject(ctx, bucket, key, domain, "")
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	defer body.Close()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return mcpErrorResult("create directory failed: " + err.Error())
	}
	// Stream into a sibling temporary file and rename on success so an
	// interrupted download never leaves a half-written target behind.
	temporary := path + ".part"
	file, err := os.OpenFile(temporary, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return mcpErrorResult("create file failed: " + err.Error())
	}
	digest := sha256.New()
	written, err := io.Copy(io.MultiWriter(file, digest), body)
	closeErr := file.Close()
	if err != nil {
		os.Remove(temporary)
		return mcpErrorResult("write file failed: " + err.Error())
	}
	if closeErr != nil {
		os.Remove(temporary)
		return mcpErrorResult("write file failed: " + closeErr.Error())
	}
	if err := os.Rename(temporary, path); err != nil {
		os.Remove(temporary)
		return mcpErrorResult("move file into place failed: " + err.Error())
	}
	return mcpTextResult(fmt.Sprintf("Qiniu Kodo %s/%s saved to %s (%s, mimeType=%s, sha256=%s)\n",
		bucket, key, path, formatSize(written), contentType, hex.EncodeToString(digest.Sum(nil))))
}

func mcpUploadObject(ctx context.Context, client *qiniuClient, args map[string]any) map[string]any {
	bucket, err := argBucket(client, args)
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	key, err := newObjectKey(args, "key", "key")
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	localPath := strings.TrimSpace(stringValue(args["local_path"]))
	content, hasContent := args["content"].(string)
	if (localPath != "") == hasContent {
		return mcpErrorResult("provide exactly one of local_path or content")
	}
	source := uploadSource{}
	if localPath != "" {
		path, size, err := resolveLocalReadPath(localPath)
		if err != nil {
			return mcpErrorResult(err.Error())
		}
		source.localPath = path
		source.size = size
	}
	if hasContent {
		if int64(len(content)) > maxInlineUploadBytes {
			return mcpErrorResult(fmt.Sprintf("content exceeds the %d MiB inline limit; use local_path", maxInlineUploadBytes>>20))
		}
		source.content = []byte(content)
		source.size = int64(len(content))
	}
	mimeType := strings.TrimSpace(stringValue(args["mime"]))
	overwrite, err := argBool(args, "overwrite", false)
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	if mimeType == "" {
		if source.localPath != "" {
			mimeType = mimeTypeForPath(source.localPath)
		} else {
			mimeType = guessMIMEType(source.content, "text/plain; charset=utf-8")
		}
	}
	result, err := client.uploadObject(ctx, bucket, key, source, mimeType, overwrite)
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	size := result.Fsize
	if parsed, parseErr := strconv.ParseInt(result.Fsize, 10, 64); parseErr == nil {
		size = formatSize(parsed) + fmt.Sprintf(" (%d bytes)", parsed)
	}
	return mcpTextResult(fmt.Sprintf("Qiniu Kodo uploaded %s/%s: size=%s mimeType=%s hash=%s\n", bucket, result.Key, size, result.MimeType, result.Hash))
}

func mcpFetchURL(ctx context.Context, client *qiniuClient, args map[string]any) map[string]any {
	target, err := validateHTTPURL(stringValue(args["url"]), "url")
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	bucket, err := argBucket(client, args)
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	key := strings.TrimSpace(stringValue(args["key"]))
	if key != "" {
		if key, err = normalizeKey(key); err != nil {
			return mcpErrorResult("key: " + err.Error())
		}
	}
	if err := client.requireWritable(); err != nil {
		return mcpErrorResult(err.Error())
	}
	result, err := client.fetchURL(ctx, target, bucket, key)
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	return mcpTextResult(fmt.Sprintf("Qiniu Kodo fetched %s/%s from %s: size=%s mimeType=%s hash=%s\n",
		bucket, result.Key, target, formatSize(result.Fsize), result.MimeType, result.Hash))
}

func mcpCopyObject(ctx context.Context, client *qiniuClient, args map[string]any) map[string]any {
	return runCopyMove(ctx, client, args, "copy")
}

func mcpMoveObject(ctx context.Context, client *qiniuClient, args map[string]any) map[string]any {
	return runCopyMove(ctx, client, args, "move")
}

func runCopyMove(ctx context.Context, client *qiniuClient, args map[string]any, action string) map[string]any {
	if err := client.requireWritable(); err != nil {
		return mcpErrorResult(err.Error())
	}
	sourceBucket, err := client.bucketOrDefault(stringValue(args["source_bucket"]))
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	sourceKey, err := argKey(args, "source_key", "source_key")
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	// dest_bucket defaults to the source bucket, not to the connection's
	// default bucket, so a plain rename stays inside one bucket.
	destBucket := sourceBucket
	if raw := strings.TrimSpace(stringValue(args["dest_bucket"])); raw != "" {
		if destBucket, err = client.validateBucket(raw); err != nil {
			return mcpErrorResult(err.Error())
		}
	}
	overwrite, err := argBool(args, "overwrite", false)
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	destKey := sourceKey
	if raw := strings.TrimSpace(stringValue(args["dest_key"])); raw != "" {
		if destKey, err = normalizeKey(raw); err != nil {
			return mcpErrorResult("dest_key: " + err.Error())
		}
	}
	var callErr error
	if action == "copy" {
		callErr = client.copyObject(ctx, sourceBucket, sourceKey, destBucket, destKey, overwrite)
	} else {
		callErr = client.moveObject(ctx, sourceBucket, sourceKey, destBucket, destKey, overwrite)
	}
	if callErr != nil {
		return mcpErrorResult(callErr.Error())
	}
	past := "copied"
	if action == "move" {
		past = "moved"
	}
	return mcpTextResult(fmt.Sprintf("Qiniu Kodo %s %s/%s -> %s/%s\n", past, sourceBucket, sourceKey, destBucket, destKey))
}

func mcpDeleteObjects(ctx context.Context, client *qiniuClient, args map[string]any) map[string]any {
	bucket, err := argBucket(client, args)
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	keys, err := argKeys(args, "keys")
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	if err := client.requireWritable(); err != nil {
		return mcpErrorResult(err.Error())
	}
	results, err := client.deleteObjects(ctx, bucket, keys)
	if err != nil {
		return mcpErrorResult(err.Error())
	}
	deleted := 0
	var builder strings.Builder
	for index, key := range keys {
		if index >= len(results) || results[index].Code != 200 {
			detail := "no result"
			if index < len(results) {
				detail = fmt.Sprintf("HTTP %d %s", results[index].Code, results[index].Data.Error)
			}
			builder.WriteString(fmt.Sprintf("%s\tfailed (%s)\n", key, detail))
			continue
		}
		deleted++
		builder.WriteString(fmt.Sprintf("%s\tdeleted\n", key))
	}
	return mcpTextResult(fmt.Sprintf("Qiniu Kodo bucket %q: %d/%d objects deleted\n%s", bucket, deleted, len(keys), builder.String()))
}
