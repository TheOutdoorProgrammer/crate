package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/TheOutdoorProgrammer/crate/internal/cache"
	"github.com/TheOutdoorProgrammer/crate/internal/db"
	pb "github.com/TheOutdoorProgrammer/crate/proto/provider"
)

type ProviderInfo struct {
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	Version     string `json:"version"`
	Address     string `json:"address"`
	Healthy     bool   `json:"healthy"`
}

type Manager struct {
	mu        sync.RWMutex
	providers map[string]*providerConn
	cache     *cache.Cache
	queries   *db.Queries
}

type providerConn struct {
	info   ProviderInfo
	conn   *grpc.ClientConn
	client pb.MusicProviderClient

	// Health is cached so request handlers never block on a gRPC round-trip.
	// healthy/checkedAt are guarded by healthMu; refreshing guards against
	// concurrent refreshes (single-flight per provider).
	healthMu   sync.Mutex
	healthy    bool
	checkedAt  time.Time
	refreshing bool
}

// healthTTL is how long a cached health verdict is served before a background
// refresh is triggered. Stale verdicts are still served (stale-while-revalidate)
// so callers never wait on the network.
const healthTTL = 15 * time.Second

// LocalProvider is the reserved provider name for entities created by the
// library importer rather than fetched from a real metadata provider. It is
// always considered healthy (the data lives in Crate's own DB), never routes
// gRPC calls, and entities carrying it can be relinked to a real provider at
// any time.
const LocalProvider = "local"

func NewManager(cache *cache.Cache, queries *db.Queries) *Manager {
	return &Manager{
		providers: make(map[string]*providerConn),
		cache:     cache,
		queries:   queries,
	}
}

// Cache returns the backing cache instance, or nil if caching is disabled.
func (m *Manager) Cache() *cache.Cache {
	if m == nil {
		return nil
	}
	return m.cache
}

func (m *Manager) RegisterProvider(ctx context.Context, name, address string) error {
	if name == LocalProvider {
		return fmt.Errorf("provider name %q is reserved for imported library entries", LocalProvider)
	}
	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return fmt.Errorf("connect to provider %s at %s: %w", name, address, err)
	}

	client := pb.NewMusicProviderClient(conn)

	infoCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	info, err := client.Info(infoCtx, &pb.InfoRequest{})
	if err != nil {
		conn.Close()
		return fmt.Errorf("info call to provider %s: %w", name, err)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if old, ok := m.providers[name]; ok {
		old.conn.Close()
	}

	m.providers[name] = &providerConn{
		info: ProviderInfo{
			Name:        info.Name,
			DisplayName: info.DisplayName,
			Version:     info.Version,
			Address:     address,
			Healthy:     true,
		},
		conn:      conn,
		client:    client,
		healthy:   true,
		checkedAt: time.Now(),
	}

	slog.Info("provider registered", "name", info.Name, "display_name", info.DisplayName, "version", info.Version)
	return nil
}

func (m *Manager) snapshot() []*providerConn {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*providerConn, 0, len(m.providers))
	for _, p := range m.providers {
		out = append(out, p)
	}
	return out
}

// ListProviders returns every registered provider with its cached health.
// It never blocks on the network.
func (m *Manager) ListProviders() []ProviderInfo {
	var infos []ProviderInfo
	for _, p := range m.snapshot() {
		info := p.info
		info.Healthy = m.cachedHealth(p)
		infos = append(infos, info)
	}
	return infos
}

// IsHealthy reports the cached health of a provider. It never blocks on the
// network: a stale verdict triggers an asynchronous refresh and is returned
// as-is until the refresh completes.
func (m *Manager) IsHealthy(name string) bool {
	if name == LocalProvider {
		return true
	}
	m.mu.RLock()
	p, ok := m.providers[name]
	m.mu.RUnlock()
	if !ok {
		return false
	}
	return m.cachedHealth(p)
}

func (m *Manager) cachedHealth(p *providerConn) bool {
	p.healthMu.Lock()
	healthy := p.healthy
	stale := time.Since(p.checkedAt) > healthTTL
	start := stale && !p.refreshing
	if start {
		p.refreshing = true
	}
	p.healthMu.Unlock()
	if start {
		go m.refreshHealth(p)
	}
	return healthy
}

func (m *Manager) refreshHealth(p *providerConn) {
	ok := m.checkHealth(p)
	p.healthMu.Lock()
	if p.healthy != ok {
		slog.Info("provider health changed", "name", p.info.Name, "healthy", ok)
	}
	p.healthy = ok
	p.checkedAt = time.Now()
	p.refreshing = false
	p.healthMu.Unlock()
}

// RunHealthMonitor proactively refreshes every provider's health on an
// interval so cached verdicts stay fresh even when nobody is asking.
// Call in a goroutine.
func (m *Manager) RunHealthMonitor(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			for _, p := range m.snapshot() {
				p.healthMu.Lock()
				start := !p.refreshing
				if start {
					p.refreshing = true
				}
				p.healthMu.Unlock()
				if start {
					go m.refreshHealth(p)
				}
			}
		}
	}
}

func (m *Manager) checkHealth(p *providerConn) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := p.client.Info(ctx, &pb.InfoRequest{})
	return err == nil
}

func (m *Manager) HasProvider(name string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.providers[name]
	return ok
}

func (m *Manager) getClient(name string) (pb.MusicProviderClient, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	p, ok := m.providers[name]
	if !ok {
		return nil, fmt.Errorf("provider %q not registered", name)
	}
	return p.client, nil
}

func (m *Manager) Primary() string {
	v, err := m.queries.GetSetting("provider_primary")
	if err != nil || v == "" {
		return "musicbrainz"
	}
	return v
}

func (m *Manager) CacheTTL() time.Duration {
	v, err := m.queries.GetSetting("cache_ttl_hours")
	if err != nil || v == "" {
		return 24 * time.Hour
	}
	var hours int
	fmt.Sscanf(v, "%d", &hours)
	if hours <= 0 {
		return 24 * time.Hour
	}
	return time.Duration(hours) * time.Hour
}

type SearchResult struct {
	Artists []*pb.ArtistResult `json:"artists"`
	Total   int32              `json:"total"`
}

func (m *Manager) Search(ctx context.Context, query string, limit, offset int32) (*SearchResult, error) {
	return m.SearchWithProvider(ctx, m.Primary(), query, limit, offset)
}

func (m *Manager) SearchWithProvider(ctx context.Context, providerName, query string, limit, offset int32) (*SearchResult, error) {
	if limit <= 0 {
		limit = 25
	}
	cacheKey := fmt.Sprintf("%s:search:%s:%d:%d", providerName, query, limit, offset)

	if data, ok := m.cache.Get(cacheKey); ok {
		var result SearchResult
		if json.Unmarshal(data, &result) == nil {
			return &result, nil
		}
	}

	client, err := m.getClient(providerName)
	if err != nil {
		return nil, err
	}

	resp, err := client.SearchArtists(ctx, &pb.SearchRequest{Query: query, Limit: limit, Offset: offset})
	if err != nil {
		return nil, fmt.Errorf("search via %s: %w", providerName, err)
	}

	artists := resp.Artists
	if artists == nil {
		artists = []*pb.ArtistResult{}
	}

	result := &SearchResult{Artists: artists, Total: resp.Total}

	if data, err := json.Marshal(result); err == nil {
		m.cache.Set(cacheKey, data, m.CacheTTL())
	}

	return result, nil
}

func (m *Manager) GetArtist(ctx context.Context, providerName, id string) (*pb.ArtistDetail, error) {
	return m.getArtist(ctx, providerName, id, false)
}

// GetArtistFresh fetches artist metadata directly from the provider, bypassing cache reads
// while refreshing the cached entry on success.
func (m *Manager) GetArtistFresh(ctx context.Context, providerName, id string) (*pb.ArtistDetail, error) {
	return m.getArtist(ctx, providerName, id, true)
}

func (m *Manager) getArtist(ctx context.Context, providerName, id string, skipCache bool) (*pb.ArtistDetail, error) {
	cacheKey := providerName + ":artist:" + id

	if !skipCache {
		if data, ok := m.cache.Get(cacheKey); ok {
			var result pb.ArtistDetail
			if json.Unmarshal(data, &result) == nil {
				return &result, nil
			}
		}
	}

	client, err := m.getClient(providerName)
	if err != nil {
		return nil, err
	}

	result, err := client.GetArtist(ctx, &pb.EntityRequest{Id: id})
	if err != nil {
		return nil, fmt.Errorf("get artist from %s: %w", providerName, err)
	}

	if data, err := json.Marshal(result); err == nil {
		m.cache.Set(cacheKey, data, m.CacheTTL())
	}

	return result, nil
}

func (m *Manager) GetArtistAlbums(ctx context.Context, providerName, id string) (*pb.AlbumList, error) {
	return m.getArtistAlbums(ctx, providerName, id, false)
}

// GetArtistAlbumsFresh fetches the artist's discography directly from the provider,
// bypassing cache reads while updating the cache when releases are returned.
func (m *Manager) GetArtistAlbumsFresh(ctx context.Context, providerName, id string) (*pb.AlbumList, error) {
	return m.getArtistAlbums(ctx, providerName, id, true)
}

func (m *Manager) getArtistAlbums(ctx context.Context, providerName, id string, skipCache bool) (*pb.AlbumList, error) {
	cacheKey := providerName + ":artist-albums:" + id

	if !skipCache {
		if data, ok := m.cache.Get(cacheKey); ok {
			var result pb.AlbumList
			if json.Unmarshal(data, &result) == nil {
				return &result, nil
			}
		}
	}

	client, err := m.getClient(providerName)
	if err != nil {
		return nil, err
	}

	result, err := client.GetArtistAlbums(ctx, &pb.EntityRequest{Id: id})
	if err != nil {
		return nil, fmt.Errorf("get artist albums from %s: %w", providerName, err)
	}

	if len(result.Albums) > 0 {
		if data, err := json.Marshal(result); err == nil {
			m.cache.Set(cacheKey, data, m.CacheTTL())
		}
	}

	return result, nil
}

func (m *Manager) GetAlbum(ctx context.Context, providerName, id string) (*pb.AlbumDetail, error) {
	return m.getAlbum(ctx, providerName, id, false)
}

// GetAlbumFresh fetches album metadata and tracklist directly from the provider,
// bypassing cache reads while updating the cache when tracks are returned.
func (m *Manager) GetAlbumFresh(ctx context.Context, providerName, id string) (*pb.AlbumDetail, error) {
	return m.getAlbum(ctx, providerName, id, true)
}

func (m *Manager) getAlbum(ctx context.Context, providerName, id string, skipCache bool) (*pb.AlbumDetail, error) {
	cacheKey := providerName + ":album:" + id

	if !skipCache {
		if data, ok := m.cache.Get(cacheKey); ok {
			var result pb.AlbumDetail
			if json.Unmarshal(data, &result) == nil {
				return &result, nil
			}
		}
	}

	client, err := m.getClient(providerName)
	if err != nil {
		return nil, err
	}

	result, err := client.GetAlbum(ctx, &pb.EntityRequest{Id: id})
	if err != nil {
		return nil, fmt.Errorf("get album from %s: %w", providerName, err)
	}

	if len(result.Tracks) > 0 {
		if data, err := json.Marshal(result); err == nil {
			m.cache.Set(cacheKey, data, m.CacheTTL())
		}
	}

	return result, nil
}

func (m *Manager) SearchArtistTracks(ctx context.Context, providerName, artistID, query string, limit int32) (*pb.ArtistTrackSearchResponse, error) {
	if limit <= 0 {
		limit = 50
	}
	cacheKey := fmt.Sprintf("%s:artist-tracks:%s:%s:%d", providerName, artistID, query, limit)

	if data, ok := m.cache.Get(cacheKey); ok {
		var result pb.ArtistTrackSearchResponse
		if json.Unmarshal(data, &result) == nil {
			return &result, nil
		}
	}

	client, err := m.getClient(providerName)
	if err != nil {
		return nil, err
	}

	result, err := client.SearchArtistTracks(ctx, &pb.ArtistTrackSearchRequest{
		ArtistId: artistID,
		Query:    query,
		Limit:    limit,
	})
	if err != nil {
		return nil, fmt.Errorf("search artist tracks from %s: %w", providerName, err)
	}

	if data, err := json.Marshal(result); err == nil {
		m.cache.Set(cacheKey, data, m.CacheTTL())
	}

	return result, nil
}

func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.providers {
		p.conn.Close()
	}
}
