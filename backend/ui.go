package main

import (
	"strings"
	"time"

	dbxpluginsdk "github.com/t8y2/dbx/plugins/sdk/go/dbx-plugin-sdk"
)

// Helpers for the plugin's own workbench that the host's generic file
// manager does not need: the bucket picker, shareable links and the
// folder-aware listing.

// uiList is the workbench's listing: the same page the filesystem
// protocol returns, plus every direct subfolder of the level. Qiniu
// interleaves folders with files in key order, so on file-heavy levels
// the folders can sit beyond the requested page; merging the complete
// folder list keeps them all visible without disturbing marker
// pagination. Workbench mutations invalidate the folder walk, so
// refreshes reflect them immediately.
func (p *plugin) uiList(values map[string]any) (any, *dbxpluginsdk.PluginError) {
	client, pluginError := p.transferClient(values)
	if pluginError != nil {
		return nil, pluginError
	}
	bucket, err := argBucket(client, values)
	if err != nil {
		return nil, invalidParams(err.Error())
	}
	prefix := stringValue(values["prefix"])
	if strings.Trim(prefix, "/") == "" {
		// "/" addresses the slash-named pseudo folder that groups keys
		// starting with the delimiter; anything else slash-only is noise.
		if prefix != "" {
			prefix = "/"
		}
	} else {
		prefix = strings.TrimLeft(prefix, "/")
		if !strings.HasSuffix(prefix, "/") {
			prefix += "/"
		}
	}
	limit := intValueOr(values["limit"], 200)
	if limit < 1 {
		limit = 1
	}
	if limit > 1000 {
		limit = 1000
	}
	ctx, cancel := filesystemContext()
	defer cancel()
	entries, nextCursor, err := listLevel(ctx, client, bucket, prefix, strings.TrimSpace(stringValue(values["cursor"])), limit)
	if err != nil {
		return nil, remoteError(err.Error())
	}
	folders, complete, foldErr := client.listPrefixFolders(ctx, bucket, prefix)
	if foldErr != nil {
		complete = false
	} else {
		known := map[string]bool{}
		for _, entry := range entries {
			known[entry.URI] = true
		}
		// folder keys are full keys that already include the prefix
		// ("docs/a/" under prefix "docs/"), so build the stub location
		// from the key itself — appending it to the prefix would double
		// it and the stub would no longer match the page entry.
		for _, folder := range folders {
			stub := directoryEntry(fsLocation{bucket: bucket, key: folder})
			if !known[stub.URI] {
				known[stub.URI] = true
				entries = append(entries, stub)
			}
		}
	}
	result := map[string]any{"entries": entries, "foldersComplete": complete}
	if nextCursor != "" {
		result["nextCursor"] = nextCursor
	}
	return result, nil
}

func (p *plugin) uiBuckets(values map[string]any) (any, *dbxpluginsdk.PluginError) {
	client, pluginError := p.transferClient(values)
	if pluginError != nil {
		return nil, pluginError
	}
	ctx, cancel := filesystemContext()
	defer cancel()
	buckets, err := client.listBuckets(ctx, "")
	if err != nil {
		return nil, remoteError(err.Error())
	}
	items := make([]map[string]any, 0, len(buckets))
	for _, bucket := range buckets {
		// domains is always present: an empty array means the lookup
		// failed or the bucket has nothing bound, so the UI can say so.
		item := map[string]any{"name": bucket, "default": bucket == client.cfg.bucket, "domains": []string{}}
		if domains, err := client.bucketDomains(ctx, bucket); err == nil {
			names := make([]string, 0, len(domains))
			for _, info := range domains {
				if info.Domain != "" {
					names = append(names, info.Domain)
				}
			}
			item["domains"] = names
		}
		items = append(items, item)
	}
	// The effective map: the workbench's persisted entries on top of the
	// connection form's domain_map — the same merge resolveDomain uses.
	merged := make(map[string]string, len(client.cfg.domainMap)+len(client.workbenchMap))
	for bucket, domain := range client.cfg.domainMap {
		merged[bucket] = domain
	}
	for bucket, domain := range client.snapshotWorkbenchMap() {
		merged[bucket] = domain
	}
	return map[string]any{
		"buckets":   items,
		"readOnly":  client.cfg.readOnly,
		"domain":    client.cfg.domain,
		"domainMap": merged,
	}, nil
}

// uiLink builds a downloadable link for one object: a plain https URL for a
// public bucket, a signed private link otherwise. The domain comes from the
// call, the connection, or the first domain bound to the bucket.
func (p *plugin) uiLink(values map[string]any) (any, *dbxpluginsdk.PluginError) {
	client, pluginError := p.transferClient(values)
	if pluginError != nil {
		return nil, pluginError
	}
	bucket, err := argBucket(client, values)
	if err != nil {
		return nil, invalidParams(err.Error())
	}
	key, err := argKey(values, "key", "key")
	if err != nil {
		return nil, invalidParams(err.Error())
	}
	seconds, err := argInt(values, "expires_secs", defaultLinkExpirySeconds, 60, maxLinkExpirySeconds)
	if err != nil {
		return nil, invalidParams(err.Error())
	}
	deadline := time.Now().Add(time.Duration(seconds) * time.Second).Unix()
	ctx, cancel := filesystemContext()
	defer cancel()
	// Domains are bound per bucket: explicit argument, the connection's
	// domain on its default bucket, otherwise the bucket's bound domains.
	domain, err := client.resolveDomain(ctx, bucket, stringValue(values["domain"]))
	if err != nil {
		return nil, invalidParams(err.Error())
	}
	if domain == "" {
		return nil, remoteError("the bucket has no bound domain; set an access domain on the connection")
	}
	private, err := client.isPrivate(ctx, bucket)
	if err != nil {
		return nil, remoteError(err.Error())
	}
	link := publicURL(domain, key, "")
	if private {
		link = client.privateURL(domain, key, "", deadline)
	}
	return map[string]any{
		"url":       link,
		"private":   private,
		"domain":    domain,
		"expiresAt": time.Unix(deadline, 0).UTC().Format(time.RFC3339),
	}, nil
}
