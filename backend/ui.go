package main

import (
	"time"

	dbxpluginsdk "github.com/t8y2/dbx/plugins/sdk/go/dbx-plugin-sdk"
)

// Helpers for the plugin's own workbench that the host's generic file
// manager does not need: the bucket picker and shareable links. The
// workbench drives browsing and mutations through the filesystem protocol.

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
	return map[string]any{
		"buckets":   items,
		"readOnly":  client.cfg.readOnly,
		"domain":    client.cfg.domain,
		"domainMap": client.cfg.domainMap,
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
