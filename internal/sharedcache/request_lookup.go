package sharedcache

import (
	"context"

	httpcache "github.com/soulteary/httpcache-kit/v4"
)

var (
	_ httpcache.RequestCache      = (*LockedCache)(nil)
	_ httpcache.VaryMetadataCache = (*LockedCache)(nil)
)

// Keep publication and marker checks in the same per-key lock interval.
func (c *LockedCache) readLocked(keys []string, retrieve func() (*httpcache.Resource, error)) (*httpcache.Resource, error) {
	release, err := c.hold(context.Background(), keys)
	if err != nil {
		return nil, err
	}
	defer release()
	res, err := retrieve()
	if err != nil {
		if res != nil {
			_ = res.Close()
		}
		return nil, err
	}
	for _, key := range keys {
		if at, marked := c.staleAtLocked(key); marked && !res.StoredAfter(at) {
			res.MarkStale()
			break
		}
	}
	return res, nil
}

func (c *LockedCache) RetrieveForRequest(key string, options httpcache.RequestLookupOptions) (*httpcache.Resource, error) {
	cache, ok := c.ExtendedCache.(httpcache.RequestCache)
	if !ok {
		return c.retrieve(key, options.Recheck)
	}
	return c.readLocked([]string{key}, func() (*httpcache.Resource, error) { return cache.RetrieveForRequest(key, options) })
}

func (c *LockedCache) ProbeVary(base string) (*httpcache.VaryMetadata, error) {
	cache, ok := c.ExtendedCache.(httpcache.VaryMetadataCache)
	if !ok {
		return nil, nil
	}
	release, err := c.hold(context.Background(), []string{base})
	if err != nil {
		return nil, err
	}
	defer release()
	return cache.ProbeVary(base)
}

func (c *LockedCache) RetrieveVary(base, variant string, meta *httpcache.VaryMetadata, options httpcache.RequestLookupOptions) (*httpcache.Resource, error) {
	cache, ok := c.ExtendedCache.(httpcache.VaryMetadataCache)
	if !ok {
		return nil, httpcache.ErrVaryChanged
	}
	return c.readLocked([]string{base, variant}, func() (*httpcache.Resource, error) {
		return cache.RetrieveVary(base, variant, meta, options)
	})
}
