package storage

import (
	"context"

	httpcache "github.com/soulteary/httpcache-kit/v4"
)

// StoreContext retains ownership/fencing values while applying the same private
// namespace as Store. Without this optional-interface forwarding, wrapping the
// cache would silently strip coordinator context at publication.
func (c *VerifiedCache) StoreContext(ctx context.Context, res *httpcache.Resource, keys ...string) error {
	if backend, ok := c.ExtendedCache.(httpcache.ContextStore); ok {
		return backend.StoreContext(ctx, res, privateCacheKeys(keys)...)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.ExtendedCache.Store(res, privateCacheKeys(keys)...)
}

var _ httpcache.ContextStore = (*VerifiedCache)(nil)

// FixedStageStoreKey returns the native key used by StoreContext so that a
// pending file cannot replace a newer generation of the same entry.
func (c *VerifiedCache) FixedStageStoreKey(key string) string {
	return privateCacheNamespace + key
}

// NewDirectStage creates a private candidate. StoreContext still applies the
// repository key namespace and the ordinary publication policy.
func (c *VerifiedCache) NewDirectStage(ctx context.Context, dir string, kind httpcache.StageKind, budget httpcache.StagingBudget) (*httpcache.DirectStage, error) {
	if backend, ok := c.ExtendedCache.(httpcache.DirectStageProvider); ok {
		return backend.NewDirectStage(ctx, dir, kind, budget)
	}
	return nil, httpcache.ErrDirectStageUnavailable
}
