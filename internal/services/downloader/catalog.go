package downloader

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/TheOutdoorProgrammer/crate/internal/models"
	"github.com/TheOutdoorProgrammer/crate/internal/provider"
	pb "github.com/TheOutdoorProgrammer/crate/proto/provider"
)

// CatalogResolver fetches album details (UPC in album metadata, ISRC in track
// metadata) from the entity's metadata provider. *provider.Manager satisfies
// it; its GetAlbum is cache-backed, so one fetch serves a whole album.
type CatalogResolver interface {
	GetAlbum(ctx context.Context, providerName, id string) (*pb.AlbumDetail, error)
}

const catalogRetryAfter = 6 * time.Hour

type catalogState struct {
	mu        sync.Mutex
	attempted map[int64]time.Time // album id -> last provider lookup
}

// SetCatalogResolver enables lazy UPC/ISRC resolution for Arcod matching.
func (s *Service) SetCatalogResolver(r CatalogResolver) {
	s.catalogResolver = r
}

// resolveCatalogIDs returns the track's ISRC and its album's UPC, filling
// them from the provider on first use and persisting them (ADR-0008). Rows
// created before these columns existed are therefore backfilled lazily, one
// album at a time, only when a track from that album is downloaded.
func (s *Service) resolveCatalogIDs(ctx context.Context, track *models.Track) (isrc, upc string) {
	ids, err := s.queries.GetTrackCatalogIDs(track.ID)
	if err != nil {
		return "", ""
	}
	isrc, upc = ids.ISRC, ids.UPC

	// Only ask the provider when something is missing and the album hasn't
	// already been looked up (an album with any ISRC set was resolved before).
	needLookup := upc == "" || (isrc == "" && !ids.AlbumHasAnyISRC)
	if !needLookup || s.catalogResolver == nil || ids.AlbumProvider == "" ||
		ids.AlbumProvider == provider.LocalProvider || ids.AlbumProviderID == "" {
		return isrc, upc
	}

	s.catalog.mu.Lock()
	if s.catalog.attempted == nil {
		s.catalog.attempted = make(map[int64]time.Time)
	}
	if last, ok := s.catalog.attempted[ids.AlbumID]; ok && time.Since(last) < catalogRetryAfter {
		s.catalog.mu.Unlock()
		return isrc, upc
	}
	s.catalog.attempted[ids.AlbumID] = time.Now()
	s.catalog.mu.Unlock()

	lookupCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	album, err := s.catalogResolver.GetAlbum(lookupCtx, ids.AlbumProvider, ids.AlbumProviderID)
	if err != nil || album == nil {
		slog.Debug("downloader: catalogue id lookup failed", "album_id", ids.AlbumID, "error", err)
		return isrc, upc
	}

	if upc == "" {
		if v := strings.TrimSpace(album.Metadata["upc"]); v != "" {
			upc = v
			_ = s.queries.SetAlbumUPC(ids.AlbumID, v)
		}
	}
	byPID := make(map[string]string)
	for _, t := range album.Tracks {
		if v := strings.ToUpper(strings.TrimSpace(t.Metadata["isrc"])); v != "" && t.Id != "" {
			byPID[t.Id] = v
		}
	}
	if len(byPID) > 0 {
		_ = s.queries.SetAlbumTrackISRCs(ids.AlbumID, byPID)
		if isrc == "" {
			isrc = byPID[ids.TrackProviderID]
		}
	}
	return isrc, upc
}
