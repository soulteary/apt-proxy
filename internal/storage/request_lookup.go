package storage

import httpcache "github.com/soulteary/httpcache-kit/v4"

var (
	_ httpcache.RequestCache      = (*VerifiedCache)(nil)
	_ httpcache.VaryMetadataCache = (*VerifiedCache)(nil)
)

func (c *VerifiedCache) RetrieveForRequest(key string, options httpcache.RequestLookupOptions) (*httpcache.Resource, error) {
	cache, ok := c.ExtendedCache.(httpcache.RequestCache)
	if !ok {
		return c.retrieve(key, options.Recheck)
	}
	res, err := cache.RetrieveForRequest(privateCacheNamespace+key, options)
	return verifyRetrieved(key, res, err)
}

func (c *VerifiedCache) ProbeVary(key string) (*httpcache.VaryMetadata, error) {
	cache, ok := c.ExtendedCache.(httpcache.VaryMetadataCache)
	if !ok {
		return nil, nil
	}
	meta, err := cache.ProbeVary(privateCacheNamespace + key)
	if err != nil {
		return nil, err
	}
	if !eligibleVaryBase(key, meta) {
		// Ordinary retrieval enforces the original policy and access accounting.
		return nil, nil
	}
	return meta, nil
}

func eligibleVaryBase(key string, meta *httpcache.VaryMetadata) bool {
	if meta == nil || meta.HasSetCookie {
		return false
	}
	if !isGETCacheKey(key) || meta.ContentLength == "" {
		return true
	}
	n, valid := declaredLength(meta.ContentLength)
	return valid && n == meta.BodySize
}

func (c *VerifiedCache) RetrieveVary(base, variant string, meta *httpcache.VaryMetadata, options httpcache.RequestLookupOptions) (*httpcache.Resource, error) {
	cache, ok := c.ExtendedCache.(httpcache.VaryMetadataCache)
	if !ok || !eligibleVaryBase(base, meta) {
		return nil, httpcache.ErrVaryChanged
	}
	res, err := cache.RetrieveVary(privateCacheNamespace+base, privateCacheNamespace+variant, meta, options)
	return verifyRetrieved(variant, res, err)
}
