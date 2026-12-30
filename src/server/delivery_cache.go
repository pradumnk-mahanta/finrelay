package server

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/pradumnk-mahanta/finrelay/src/crypto"
	"github.com/pradumnk-mahanta/finrelay/src/store"
)

const (
	// DefaultDeliveryCacheTTL bounds how long resolved tokens, servers, and settings stay cached
	// in memory on the Delivery hot path. Mutations from Admin and upstream 401s invalidate immediately.
	DefaultDeliveryCacheTTL = 30 * time.Second
	lastSeenDebounce        = time.Minute
	maxDeliveryCacheEntries = 4096
)

type cachedTokenEntry struct {
	user          store.User
	effectiveMode store.DeliveryMode
	kind          store.ManifestKind
	expiresAt     time.Time
}

type cachedServerEntry struct {
	server    store.JellyfinServer
	expiresAt time.Time
}

// DeliveryCache caches hot-path Delivery lookups (manifest tokens, server configs, and global
// delivery settings) in memory and debounces asynchronous last_seen_at writes so concurrent
// catalog/poster/Range bursts do not contend on SQLite's single connection.
type DeliveryCache struct {
	ttl    time.Duration
	now    func() time.Time
	logger *slog.Logger

	mu             sync.RWMutex
	tokens         map[string]cachedTokenEntry
	servers        map[string]cachedServerEntry
	deliveryBase   string
	baseSet        bool
	baseExp        time.Time
	catalogSort    store.CatalogSort
	catalogSortSet bool
	catalogSortExp time.Time

	touchMu    sync.Mutex
	lastTouch  map[string]time.Time
	touchInFly map[string]bool
	touchWG    sync.WaitGroup
}

// NewDeliveryCache constructs an in-memory Delivery lookup cache with the given TTL.
func NewDeliveryCache(ttl time.Duration, logger *slog.Logger) *DeliveryCache {
	if ttl <= 0 {
		ttl = DefaultDeliveryCacheTTL
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &DeliveryCache{
		ttl:        ttl,
		now:        time.Now,
		logger:     logger,
		tokens:     make(map[string]cachedTokenEntry),
		servers:    make(map[string]cachedServerEntry),
		lastTouch:  make(map[string]time.Time),
		touchInFly: make(map[string]bool),
	}
}

// ResolveManifestToken resolves a primary or Direct manifest token through the cache, falling back
// to SQLite. Seerr-only manifest tokens fail closed with store.ErrNotFound.
func (c *DeliveryCache) ResolveManifestToken(ctx context.Context, st *store.Store, rawToken string) (*store.User, store.DeliveryMode, bool, error) {
	u, mode, kind, err := c.ResolveManifestTokenWithKind(ctx, st, rawToken)
	if err != nil {
		return nil, "", false, err
	}
	if kind == store.ManifestKindSeerr {
		return nil, "", false, store.ErrNotFound
	}
	return u, mode, kind == store.ManifestKindDirect, nil
}

// ResolveManifestTokenWithKind resolves a Proxied, Direct, or Seerr manifest token through the cache,
// falling back to SQLite.
func (c *DeliveryCache) ResolveManifestTokenWithKind(ctx context.Context, st *store.Store, rawToken string) (*store.User, store.DeliveryMode, store.ManifestKind, error) {
	if c == nil || rawToken == "" {
		return st.ResolveManifestTokenWithKind(ctx, rawToken)
	}
	hash := crypto.HashToken(rawToken)
	now := c.now()

	c.mu.RLock()
	entry, ok := c.tokens[hash]
	c.mu.RUnlock()
	if ok && now.Before(entry.expiresAt) {
		u := entry.user
		return &u, entry.effectiveMode, entry.kind, nil
	}

	user, mode, kind, err := st.ResolveManifestTokenWithKind(ctx, rawToken)
	if err != nil {
		return nil, "", "", err
	}

	c.mu.Lock()
	if len(c.tokens) >= maxDeliveryCacheEntries {
		for k, v := range c.tokens {
			if !now.Before(v.expiresAt) {
				delete(c.tokens, k)
			}
		}
		if len(c.tokens) >= maxDeliveryCacheEntries {
			clear(c.tokens)
		}
	}
	c.tokens[hash] = cachedTokenEntry{
		user:          *user,
		effectiveMode: mode,
		kind:          kind,
		expiresAt:     now.Add(c.ttl),
	}
	c.mu.Unlock()

	u := *user
	return &u, mode, kind, nil
}

// GetServer returns a cached JellyfinServer or loads it from SQLite.
func (c *DeliveryCache) GetServer(ctx context.Context, st *store.Store, serverID string) (*store.JellyfinServer, error) {
	if c == nil || serverID == "" {
		return st.GetServer(ctx, serverID)
	}
	now := c.now()

	c.mu.RLock()
	entry, ok := c.servers[serverID]
	c.mu.RUnlock()
	if ok && now.Before(entry.expiresAt) {
		srv := entry.server
		return &srv, nil
	}

	srv, err := st.GetServer(ctx, serverID)
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	c.servers[serverID] = cachedServerEntry{
		server:    *srv,
		expiresAt: now.Add(c.ttl),
	}
	c.mu.Unlock()

	copySrv := *srv
	return &copySrv, nil
}

// GetDeliveryBaseURL returns the cached global default_delivery_base_url setting.
func (c *DeliveryCache) GetDeliveryBaseURL(ctx context.Context, st *store.Store) string {
	if c == nil {
		val, err := st.GetSetting(ctx, store.SettingDefaultDeliveryBaseURL)
		if err != nil {
			return ""
		}
		return val
	}
	now := c.now()
	c.mu.RLock()
	if c.baseSet && now.Before(c.baseExp) {
		val := c.deliveryBase
		c.mu.RUnlock()
		return val
	}
	c.mu.RUnlock()

	val, err := st.GetSetting(ctx, store.SettingDefaultDeliveryBaseURL)
	if err != nil {
		val = ""
	}
	c.mu.Lock()
	c.deliveryBase = val
	c.baseSet = true
	c.baseExp = now.Add(c.ttl)
	c.mu.Unlock()
	return val
}

// GetCatalogSort returns the cached catalog_sort setting, defaulting to CatalogSortDateCreated.
func (c *DeliveryCache) GetCatalogSort(ctx context.Context, st *store.Store) store.CatalogSort {
	if c == nil {
		val, err := st.GetSetting(ctx, store.SettingCatalogSort)
		if err == nil {
			if cs := store.CatalogSort(strings.ToLower(strings.TrimSpace(val))); cs.Valid() {
				return cs
			}
		}
		return store.CatalogSortDateCreated
	}
	now := c.now()
	c.mu.RLock()
	if c.catalogSortSet && now.Before(c.catalogSortExp) {
		val := c.catalogSort
		c.mu.RUnlock()
		return val
	}
	c.mu.RUnlock()

	mode := store.CatalogSortDateCreated
	if val, err := st.GetSetting(ctx, store.SettingCatalogSort); err == nil {
		if cs := store.CatalogSort(strings.ToLower(strings.TrimSpace(val))); cs.Valid() {
			mode = cs
		}
	}
	c.mu.Lock()
	c.catalogSort = mode
	c.catalogSortSet = true
	c.catalogSortExp = now.Add(c.ttl)
	c.mu.Unlock()
	return mode
}

// TouchLastSeenAsync updates users.last_seen_at at most once per minute per user without
// blocking the calling Delivery HTTP handler.
func (c *DeliveryCache) TouchLastSeenAsync(st *store.Store, userID string, userLastSeen *time.Time) {
	if c == nil || userID == "" {
		return
	}
	now := c.now().UTC()
	if userLastSeen != nil && now.Sub(*userLastSeen) <= lastSeenDebounce {
		return
	}

	c.touchMu.Lock()
	if c.touchInFly[userID] {
		c.touchMu.Unlock()
		return
	}
	if prev, ok := c.lastTouch[userID]; ok && now.Sub(prev) <= lastSeenDebounce {
		c.touchMu.Unlock()
		return
	}
	c.touchInFly[userID] = true
	c.lastTouch[userID] = now
	c.touchWG.Add(1)
	c.touchMu.Unlock()

	go func() {
		defer c.touchWG.Done()
		defer func() {
			c.touchMu.Lock()
			delete(c.touchInFly, userID)
			c.touchMu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := st.TouchUserLastSeen(ctx, userID, now); err != nil {
			c.logger.Warn("touch user last_seen_at", "user_id", userID, "error", err)
		}
	}()
}

// Wait blocks until all in-flight asynchronous last_seen_at updates complete.
func (c *DeliveryCache) Wait() {
	if c == nil {
		return
	}
	c.touchWG.Wait()
}

// InvalidateUser immediately evicts all cached token entries belonging to userID.
func (c *DeliveryCache) InvalidateUser(userID string) {
	if c == nil || userID == "" {
		return
	}
	c.mu.Lock()
	for k, v := range c.tokens {
		if v.user.ID == userID {
			delete(c.tokens, k)
		}
	}
	c.mu.Unlock()
}

// InvalidateServer immediately evicts serverID from cache.
func (c *DeliveryCache) InvalidateServer(serverID string) {
	if c == nil || serverID == "" {
		return
	}
	c.mu.Lock()
	delete(c.servers, serverID)
	c.mu.Unlock()
}

// InvalidateSettings immediately clears cached global Delivery settings.
func (c *DeliveryCache) InvalidateSettings() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.baseSet = false
	c.deliveryBase = ""
	c.catalogSortSet = false
	c.catalogSort = ""
	c.mu.Unlock()
}
