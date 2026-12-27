package main

import (
	"context"
	"fmt"
	"strings"

	dbxpluginsdk "github.com/t8y2/dbx/plugins/sdk/go/dbx-plugin-sdk"
)

const (
	accessRead  = "read"
	accessWrite = "write"
	accessFull  = "full"
)

// toolMeta is the sidecar's declaration of one MCP tool. The manifest's
// mcp.tools block must agree with name/toolset/access; a test enforces it.
type toolMeta struct {
	name        string
	toolset     string
	access      string
	description string
	schema      map[string]any
}

type toolHandler func(ctx context.Context, client *qiniuClient, args map[string]any) map[string]any

// prop keeps schema properties in declaration order for stable output.
type prop struct {
	key    string
	schema map[string]any
}

func strProp(description string) map[string]any {
	return map[string]any{"type": "string", "description": description}
}

func enumProperty(description string, values []string, fallback string) map[string]any {
	items := make([]any, 0, len(values))
	for _, value := range values {
		items = append(items, value)
	}
	schema := map[string]any{"type": "string", "enum": items, "description": description}
	if fallback != "" {
		schema["default"] = fallback
	}
	return schema
}

func intProperty(description string, minimum, maximum, fallback int) map[string]any {
	return map[string]any{
		"type":        "integer",
		"minimum":     minimum,
		"maximum":     maximum,
		"default":     fallback,
		"description": description,
	}
}

func boolProperty(description string, fallback bool) map[string]any {
	return map[string]any{"type": "boolean", "default": fallback, "description": description}
}

func stringArrayProperty(description string, maxItems int) map[string]any {
	return map[string]any{
		"type":        "array",
		"items":       map[string]any{"type": "string"},
		"maxItems":    maxItems,
		"description": description,
	}
}

func connectionProperty() map[string]any {
	return map[string]any{
		"type":        "string",
		"description": "DBX 七牛云连接 ID。由宿主自动绑定并填写，调用时无需提供。",
	}
}

func inputSchema(required []string, props ...prop) map[string]any {
	properties := map[string]any{}
	for _, item := range props {
		properties[item.key] = item.schema
	}
	schema := map[string]any{"type": "object", "properties": properties}
	if len(required) > 0 {
		items := make([]any, 0, len(required))
		for _, item := range required {
			items = append(items, item)
		}
		schema["required"] = items
	}
	return schema
}

func tool(name, toolset, access, description string, schema map[string]any) toolMeta {
	return toolMeta{name: name, toolset: toolset, access: access, description: description, schema: schema}
}

// annotations follows MCP tool annotations: read tools never mutate, write
// tools mutate without destroying, full tools may delete data.
func (m toolMeta) annotations() map[string]any {
	switch m.access {
	case accessWrite:
		return map[string]any{"readOnlyHint": false, "destructiveHint": false, "idempotentHint": true, "openWorldHint": true}
	case accessFull:
		return map[string]any{"readOnlyHint": false, "destructiveHint": true, "idempotentHint": true, "openWorldHint": true}
	default:
		return map[string]any{"readOnlyHint": true, "destructiveHint": false, "idempotentHint": true, "openWorldHint": true}
	}
}

func toolCatalog() []toolMeta {
	catalog := append([]toolMeta{}, objectToolDefinitions()...)
	catalog = append(catalog, shareToolDefinitions()...)
	catalog = append(catalog, bucketToolDefinitions()...)
	catalog = append(catalog, cdnToolDefinitions()...)
	return catalog
}

func toolHandlers() map[string]toolHandler {
	return map[string]toolHandler{
		"list_objects":     mcpListObjects,
		"stat_objects":     mcpStatObjects,
		"get_object":       mcpGetObject,
		"upload_object":    mcpUploadObject,
		"fetch_url":        mcpFetchURL,
		"copy_object":      mcpCopyObject,
		"move_object":      mcpMoveObject,
		"delete_objects":   mcpDeleteObjects,
		"sign_private_url": mcpSignPrivateURL,
		"build_image_url":  mcpBuildImageURL,
		"get_bucket_info":  mcpGetBucketInfo,
		"list_buckets":     mcpListBuckets,
		"refresh_urls":     mcpRefreshURLs,
		"prefetch_urls":    mcpPrefetchURLs,
	}
}

// mcpToolsResult is the host's discovery payload: the full catalog with
// annotations and input schemas. connectionId is declared on every tool so
// the host binds the saved connection and strips it before the model sees it.
func mcpToolsResult() map[string]any {
	catalog := toolCatalog()
	tools := make([]any, 0, len(catalog))
	for _, meta := range catalog {
		tools = append(tools, map[string]any{
			"name":        meta.name,
			"description": meta.description,
			"annotations": meta.annotations(),
			"inputSchema": meta.schema,
		})
	}
	return map[string]any{"tools": tools}
}

// qiniuToolsResult backs the workbench page, which shows the same catalog
// with the toolset and access level the manifest declares.
func qiniuToolsResult() map[string]any {
	toolsets := []map[string]any{
		{"id": "objects", "title": "对象", "description": "浏览与管理 Kodo 空间中的对象。"},
		{"id": "share", "title": "链接", "description": "私有下载链接与图片处理链接。"},
		{"id": "bucket", "title": "空间", "description": "空间元数据、域名与空间列表。"},
		{"id": "cdn", "title": "CDN", "description": "刷新与预取 CDN 缓存。"},
	}
	tools := make([]any, 0)
	for _, meta := range toolCatalog() {
		tools = append(tools, map[string]any{
			"name":        meta.name,
			"description": meta.description,
			"toolset":     meta.toolset,
			"access":      meta.access,
		})
	}
	return map[string]any{"toolsets": toolsets, "tools": tools}
}

func mcpTextResult(text string) map[string]any {
	return map[string]any{
		"content": []any{map[string]any{"type": "text", "text": text}},
		"isError": false,
	}
}

func mcpErrorResult(message string) map[string]any {
	return map[string]any{
		"content": []any{map[string]any{"type": "text", "text": message}},
		"isError": true,
	}
}

func findTool(catalog []toolMeta, name string) *toolMeta {
	for index := range catalog {
		if catalog[index].name == name {
			return &catalog[index]
		}
	}
	return nil
}

func (p *plugin) callMCPTool(values map[string]any) (any, *dbxpluginsdk.PluginError) {
	toolName := strings.TrimSpace(stringValue(values["tool"]))
	if toolName == "" {
		return mcpErrorResult("Missing tool name"), nil
	}
	arguments := map[string]any{}
	if rawArguments, exists := values["arguments"]; exists && rawArguments != nil {
		typed, ok := rawArguments.(map[string]any)
		if !ok {
			return mcpErrorResult("Tool arguments must be a JSON object"), nil
		}
		arguments = typed
	}
	catalog := toolCatalog()
	meta := findTool(catalog, toolName)
	if meta == nil {
		return mcpErrorResult("Unknown Qiniu Kodo tool: " + toolName), nil
	}
	client, err := p.resolveMCPClient(values)
	if err != nil {
		return mcpErrorResult(err.Error()), nil
	}
	if meta.access != accessRead && client.cfg.readOnly {
		return mcpErrorResult(fmt.Sprintf("%s: %s is unavailable on this connection", errReadOnly, toolName)), nil
	}
	handler := toolHandlers()[toolName]
	if handler == nil {
		return mcpErrorResult("Qiniu Kodo tool has no implementation: " + toolName), nil
	}
	ctx, cancel := requestContext(queryTimeout)
	defer cancel()
	return handler(ctx, client, arguments), nil
}

// resolveMCPClient binds a tool call to a Qiniu connection. Built-in AI calls
// carry the open connection's lifecycle payload; external MCP calls may arrive
// without connection/connect having been invoked in this sidecar, so a
// transient client is built from the host-generated lifecycle connection.
func (p *plugin) resolveMCPClient(values map[string]any) (*qiniuClient, error) {
	if lifecycle, ok := values["lifecycle"].(map[string]any); ok {
		if connection, ok := lifecycle["connection"].(map[string]any); ok && len(connection) > 0 {
			connectionID := strings.TrimSpace(stringValue(connection["id"]))
			if connectionID != "" {
				if existing := p.connectedClient(connectionID); existing != nil && boolValue(connection["read_only"]) == existing.cfg.readOnly {
					return existing, nil
				}
				configuration, pluginError := parseConnectionConfig(map[string]any{"connection": connection})
				if pluginError != nil {
					return nil, fmt.Errorf("Qiniu lifecycle connection is invalid: %s", pluginError.Message)
				}
				return newClient(configuration), nil
			}
		}
	}
	if connectionID := strings.TrimSpace(stringValue(values["connectionId"])); connectionID != "" {
		if existing := p.connectedClient(connectionID); existing != nil {
			return existing, nil
		}
		return nil, fmt.Errorf("Qiniu connection %q is not open; open or attach it first", connectionID)
	}
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	var only *qiniuClient
	count := 0
	for _, client := range p.clients {
		only = client
		count++
	}
	if count == 1 {
		return only, nil
	}
	return nil, fmt.Errorf("no Qiniu connection is bound to this tool call; open or attach a Qiniu connection first")
}
