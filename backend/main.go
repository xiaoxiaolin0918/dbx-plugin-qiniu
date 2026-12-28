package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	dbxpluginsdk "github.com/t8y2/dbx/plugins/sdk/go/dbx-plugin-sdk"
)

const (
	pluginID               = "io.github.xiaoxiaolin.qiniu"
	pluginVersion          = "0.5.0"
	connectionProviderID   = pluginID + ".connection"
	connectionDatabaseType = "qiniu"
)

type plugin struct {
	mutex   sync.RWMutex
	clients map[string]*qiniuClient

	transfersMu sync.Mutex
	uploads     map[string]*uploadSession
	downloads   map[string]*downloadSession
	janitor     sync.Once
}

func (p *plugin) Handle(
	_ dbxpluginsdk.RequestContext,
	method string,
	params json.RawMessage,
	_ *dbxpluginsdk.Emitter,
) (any, *dbxpluginsdk.PluginError) {
	values, pluginError := decodeParams(params)
	if pluginError != nil {
		return nil, pluginError
	}

	switch method {
	case "connection/test":
		return p.testConnection(values)
	case "connection/connect":
		return p.connect(values)
	case "connection/disconnect":
		return p.disconnect(values)
	case "qiniu/ping":
		return map[string]any{
			"ok":           true,
			"plugin":       pluginID,
			"language":     "go",
			"connectionId": stringValue(values["connectionId"]),
		}, nil
	case "qiniu/status":
		return p.withClient(values, func(client *qiniuClient) (any, error) {
			ctx, cancel := requestContext(client.cfg.timeout + 5*time.Second)
			defer cancel()
			return client.status(ctx)
		})
	case "qiniu/tools":
		return qiniuToolsResult(), nil
	case "qiniu/buckets":
		return p.uiBuckets(values)
	case "qiniu/list":
		return p.uiList(values)
	case "qiniu/domain-map/set":
		return p.uiSetDomainMap(values)
	case "qiniu/link":
		return p.uiLink(values)
	case "qiniu/upload/open":
		return p.uploadOpen(values)
	case "qiniu/upload/write":
		return p.uploadWrite(values)
	case "qiniu/upload/finish":
		return p.uploadFinish(values)
	case "qiniu/upload/abort":
		return p.uploadAbort(values)
	case "qiniu/download/open":
		return p.downloadOpen(values)
	case "qiniu/download/read":
		return p.downloadRead(values)
	case "qiniu/download/close":
		return p.downloadClose(values)
	case "filesystem/list":
		return p.fsList(values)
	case "filesystem/read":
		return p.fsRead(values)
	case "filesystem/write":
		return p.fsWrite(values)
	case "filesystem/createDirectory":
		return p.fsCreateDirectory(values)
	case "filesystem/delete":
		return p.fsDelete(values)
	case "filesystem/rename":
		return p.fsRename(values)
	case "mcp/tools":
		return mcpToolsResult(), nil
	case "mcp/call":
		return p.callMCPTool(values)
	default:
		return nil, dbxpluginsdk.MethodNotFound(method)
	}
}

func (p *plugin) testConnection(values map[string]any) (any, *dbxpluginsdk.PluginError) {
	if pluginError := requireProvider(values); pluginError != nil {
		return nil, pluginError
	}
	configuration, pluginError := parseConnectionConfig(values)
	if pluginError != nil {
		return nil, pluginError
	}
	client := newClient(configuration)
	ctx, cancel := requestContext(configuration.timeout + 5*time.Second)
	defer cancel()
	summary, err := client.checkConnection(ctx)
	if err != nil {
		return nil, remoteError(err.Error())
	}
	message := "Qiniu Kodo connection succeeded"
	if bucket, _ := summary["bucket"].(string); bucket != "" {
		message += fmt.Sprintf(" (bucket %s, region %s)", bucket, summary["region"])
	} else if count, ok := summary["bucketCount"].(int); ok {
		message += fmt.Sprintf(" (%d buckets visible)", count)
	}
	return map[string]any{"success": true, "message": message, "summary": summary}, nil
}

func (p *plugin) connect(values map[string]any) (any, *dbxpluginsdk.PluginError) {
	if pluginError := requireProvider(values); pluginError != nil {
		return nil, pluginError
	}
	configuration, pluginError := parseConnectionConfig(values)
	if pluginError != nil {
		return nil, pluginError
	}
	client := newClient(configuration)
	ctx, cancel := requestContext(configuration.timeout + 5*time.Second)
	defer cancel()
	summary, err := client.checkConnection(ctx)
	if err != nil {
		return nil, remoteError(err.Error())
	}
	p.mutex.Lock()
	p.clients[configuration.id] = client
	p.mutex.Unlock()
	return map[string]any{"success": true, "summary": summary}, nil
}

func (p *plugin) disconnect(values map[string]any) (any, *dbxpluginsdk.PluginError) {
	configuration, pluginError := parseConnectionConfig(values)
	if pluginError != nil {
		// Disconnect should still succeed when the saved payload is no longer
		// parseable; tearing down the session must never strand a sidecar.
		connectionID, idError := requireConnectionID(values)
		if idError != nil {
			return nil, pluginError
		}
		if client := p.connectedClient(connectionID); client != nil {
			p.abortClientTransfers(client)
		}
		p.mutex.Lock()
		delete(p.clients, connectionID)
		p.mutex.Unlock()
		return map[string]any{"success": true}, nil
	}
	if client := p.connectedClient(configuration.id); client != nil {
		p.abortClientTransfers(client)
	}
	p.mutex.Lock()
	delete(p.clients, configuration.id)
	p.mutex.Unlock()
	return map[string]any{"success": true}, nil
}

func (p *plugin) withClient(
	values map[string]any,
	operation func(*qiniuClient) (any, error),
) (any, *dbxpluginsdk.PluginError) {
	connectionID, pluginError := requireConnectionID(values)
	if pluginError != nil {
		return nil, pluginError
	}
	client := p.connectedClient(connectionID)
	if client == nil {
		return nil, remoteError("Qiniu Kodo connection is not open")
	}
	result, err := operation(client)
	if err != nil {
		var requestErr *requestError
		if errors.As(err, &requestErr) {
			return nil, requestErr.pluginError
		}
		return nil, remoteError(err.Error())
	}
	return result, nil
}

func (p *plugin) connectedClient(connectionID string) *qiniuClient {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	return p.clients[connectionID]
}

// status backs the workbench overview. Network failures surface as the
// status error rather than as an empty page.
func (c *qiniuClient) status(ctx context.Context) (map[string]any, error) {
	summary, err := c.checkConnection(ctx)
	if err != nil {
		return nil, err
	}
	result := map[string]any{
		"connectionId": c.cfg.id,
		"accessKey":    maskAccessKey(c.cfg.accessKey),
		"bucket":       c.cfg.bucket,
		"region":       summary["region"],
		"domain":       c.cfg.domain,
		"readOnly":     c.cfg.readOnly,
		"bucketCount":  summary["bucketCount"],
		"private":      summary["private"],
	}
	if c.cfg.bucket != "" {
		if domains, err := c.bucketDomains(ctx, c.cfg.bucket); err == nil {
			names := make([]string, 0, len(domains))
			for _, domain := range domains {
				names = append(names, domain.Domain)
			}
			result["domains"] = names
		}
	}
	return result, nil
}

func maskAccessKey(accessKey string) string {
	if len(accessKey) <= 12 {
		return "****"
	}
	return accessKey[:4] + "…" + accessKey[len(accessKey)-4:]
}

func main() {
	metadata := dbxpluginsdk.Metadata{
		ID:           pluginID,
		Version:      pluginVersion,
		Capabilities: []string{"connections"},
	}
	handler := &plugin{clients: map[string]*qiniuClient{}}
	handler.initTransfers()
	server := dbxpluginsdk.NewServer(metadata, handler)
	if err := server.Serve(); err != nil {
		log.Fatal("DBX Qiniu Kodo sidecar stopped: ", err)
	}
}
