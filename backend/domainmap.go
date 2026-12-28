package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	dbxpluginsdk "github.com/t8y2/dbx/plugins/sdk/go/dbx-plugin-sdk"
)

// The workbench's 域名映射 dialog persists its bucket→domain pairs here so
// they apply EVERYWHERE — MCP/AI tools included — not just to the
// workbench's own calls. One file, keyed by connection id; the connection
// form's domain_map stays as the lower-priority layer.
const workbenchMapFile = "domain-maps.json"

func workbenchMapPath() (string, error) {
	dir, err := dbxpluginsdk.EnsureDataDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, workbenchMapFile), nil
}

// loadWorkbenchMaps reads every persisted map. A missing or corrupt file
// simply means no workbench overrides; saving rewrites the whole file so
// corruption never needs manual repair.
func loadWorkbenchMaps() map[string]map[string]string {
	maps := map[string]map[string]string{}
	path, err := workbenchMapPath()
	if err != nil {
		return maps
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return maps
	}
	if err := json.Unmarshal(raw, &maps); err != nil {
		return map[string]map[string]string{}
	}
	return maps
}

// saveWorkbenchMap validates and persists one connection's workbench map
// (empty entries dropped), returning the cleaned map. Accepts the decoded
// JSON shape (map[string]any) and in-process map[string]string alike.
func saveWorkbenchMap(connectionID string, raw any) (map[string]string, error) {
	values, ok := raw.(map[string]any)
	if !ok {
		values = map[string]any{}
		if stringMap, isStringMap := raw.(map[string]string); isStringMap {
			for bucket, domain := range stringMap {
				values[bucket] = domain
			}
		} else if raw != nil {
			return nil, fmt.Errorf("map must be an object of bucket => domain")
		}
	}
	pairs := make([]string, 0, len(values))
	for bucket, domain := range values {
		domainText, ok := domain.(string)
		if !ok {
			return nil, fmt.Errorf("domain for %q must be a string", bucket)
		}
		domainText = strings.TrimSpace(domainText)
		if domainText == "" {
			continue // blank = fall back to automatic resolution
		}
		pairs = append(pairs, bucket+"="+domainText)
	}
	cleaned, err := parseDomainMap(strings.Join(pairs, ";"))
	if err != nil {
		return nil, err
	}

	all := loadWorkbenchMaps()
	if connectionID == "" {
		return nil, fmt.Errorf("connectionId is required")
	}
	if len(cleaned) == 0 {
		delete(all, connectionID)
	} else {
		all[connectionID] = cleaned
	}
	path, err := workbenchMapPath()
	if err != nil {
		return nil, err
	}
	encoded, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		return nil, err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, encoded, 0o600); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return nil, err
	}
	return cleaned, nil
}

// workbenchMapFor returns the persisted map of one connection (empty when
// none was saved).
func workbenchMapFor(connectionID string) map[string]string {
	if connectionID == "" {
		return nil
	}
	if mapped, ok := loadWorkbenchMaps()[connectionID]; ok {
		return mapped
	}
	return nil
}

// withWorkbenchMap installs a persisted map on the client (and swaps it
// atomically when the dialog saves again).
func (c *qiniuClient) withWorkbenchMap(mapped map[string]string) {
	c.workbenchMu.Lock()
	c.workbenchMap = mapped
	c.workbenchMu.Unlock()
}

func (c *qiniuClient) workbenchDomain(bucket string) (string, bool) {
	c.workbenchMu.RLock()
	defer c.workbenchMu.RUnlock()
	domain, ok := c.workbenchMap[bucket]
	return domain, ok
}

// snapshotWorkbenchMap copies the persisted map for reporting (the merged
// view in qiniu/buckets).
func (c *qiniuClient) snapshotWorkbenchMap() map[string]string {
	c.workbenchMu.RLock()
	defer c.workbenchMu.RUnlock()
	snapshot := make(map[string]string, len(c.workbenchMap))
	for bucket, domain := range c.workbenchMap {
		snapshot[bucket] = domain
	}
	return snapshot
}

var workbenchMapWriteMu sync.Mutex

// uiSetDomainMap handles qiniu/domain-map/set: persist the dialog's map
// for this connection and apply it to the live client immediately, so
// MCP/AI tools pick it up without reopening the connection.
func (p *plugin) uiSetDomainMap(values map[string]any) (any, *dbxpluginsdk.PluginError) {
	client, pluginError := p.transferClient(values)
	if pluginError != nil {
		return nil, pluginError
	}
	connectionID := stringValue(values["connectionId"])
	if connectionID == "" {
		connectionID = client.cfg.id
	}
	workbenchMapWriteMu.Lock()
	cleaned, err := saveWorkbenchMap(connectionID, values["map"])
	workbenchMapWriteMu.Unlock()
	if err != nil {
		return nil, invalidParams(err.Error())
	}
	client.withWorkbenchMap(cleaned)
	return map[string]any{"domainMap": cleaned, "saved": true}, nil
}
