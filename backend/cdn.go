package main

import (
	"context"
	"fmt"

	"github.com/qiniu/go-sdk/v7/cdn"
)

func (c *qiniuClient) refreshURLs(ctx context.Context, urls, dirs []string) (cdn.RefreshResp, error) {
	result, err := runWithContext(ctx, func() (cdn.RefreshResp, error) {
		return c.cdnManager.RefreshUrlsAndDirs(urls, dirs)
	})
	if err != nil {
		return cdn.RefreshResp{}, wrapCall("CDN refresh failed", err)
	}
	if result.Code != 200 {
		return result, fmt.Errorf("CDN refresh rejected: %s (code %d)", result.Error, result.Code)
	}
	return result, nil
}

func (c *qiniuClient) prefetchURLs(ctx context.Context, urls []string) (cdn.PrefetchResp, error) {
	result, err := runWithContext(ctx, func() (cdn.PrefetchResp, error) {
		return c.cdnManager.PrefetchUrls(urls)
	})
	if err != nil {
		return cdn.PrefetchResp{}, wrapCall("CDN prefetch failed", err)
	}
	if result.Code != 200 {
		return result, fmt.Errorf("CDN prefetch rejected: %s (code %d)", result.Error, result.Code)
	}
	return result, nil
}
