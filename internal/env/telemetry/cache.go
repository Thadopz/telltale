package telemetry

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Thadopz/telltale/internal/authz"
)

const (
	defaultCacheTTL     = 30 * time.Second
	defaultCacheEntries = 256
)

type cacheEntry struct {
	value     any
	expiresAt time.Time
}

// ScopeCache caches identical read-only telemetry queries within the same
// tenant, principal, role set, and source binding.
type ScopeCache struct {
	ttl     time.Duration
	maxSize int
	now     func() time.Time

	mu      sync.Mutex
	entries map[string]cacheEntry
}

func NewScopeCache(ttl time.Duration, maxSize int) *ScopeCache {
	if ttl <= 0 {
		ttl = defaultCacheTTL
	}
	if maxSize <= 0 {
		maxSize = defaultCacheEntries
	}
	return &ScopeCache{
		ttl:     ttl,
		maxSize: maxSize,
		now:     time.Now,
		entries: make(map[string]cacheEntry, maxSize),
	}
}

func CacheKey(ctx context.Context, operation string, source SourceConfig, query any) string {
	p := authz.PrincipalFromContext(ctx)
	roles := slices.Clone(p.Roles)
	slices.Sort(roles)
	payload, _ := json.Marshal(query)
	raw := strings.Join([]string{
		p.TenantID,
		p.UserID,
		strings.Join(roles, ","),
		string(authz.AgentScopeFromContext(ctx)),
		operation,
		SourceBinding(source),
		string(payload),
	}, "\x00")
	digest := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(digest[:])
}

func (c *ScopeCache) Get(key string) (any, bool) {
	if c == nil || key == "" {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	if !entry.expiresAt.After(c.now()) {
		delete(c.entries, key)
		return nil, false
	}
	return entry.value, true
}

func (c *ScopeCache) Set(key string, value any) {
	if c == nil || key == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if len(c.entries) >= c.maxSize {
		for k, v := range c.entries {
			if !v.expiresAt.After(now) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= c.maxSize {
			for k := range c.entries {
				delete(c.entries, k)
				break
			}
		}
	}
	c.entries[key] = cacheEntry{
		value:     value,
		expiresAt: now.Add(c.ttl),
	}
}
