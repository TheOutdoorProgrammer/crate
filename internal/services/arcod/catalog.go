package arcod

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/TheOutdoorProgrammer/crate/internal/matching"
)

// Catalogue-identifier matching (see ADR-0008).
//
// Title matching breaks down across scripts: the metadata provider may give
// "Kenshi Yonezu – Lemon" while Arcod (Qobuz) lists "米津玄師". ISRC (recording)
// and UPC (release barcode) are language-independent, so when the provider
// supplies them we match on those first and only fall back to fuzzy titles
// when neither resolves.

const (
	albumTracksCacheTTL = 30 * time.Minute
	upcCacheTTL         = 6 * time.Hour
	upcNegativeCacheTTL = 1 * time.Hour
)

type upcEntry struct {
	albumID   string
	expiresAt time.Time
}

// normalizeISRC uppercases and strips separators ("JP-U90-18-00227" → "JPU901800227").
func normalizeISRC(s string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(s) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// normalizeUPC keeps digits and drops leading zeros, so a 12-digit UPC-A and
// its 13-digit EAN form ("0" + UPC) compare equal.
func normalizeUPC(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return strings.TrimLeft(b.String(), "0")
}

// upcQueries returns the search strings to try for a barcode: as given, then
// the alternate 12/13-digit form.
func upcQueries(raw string) []string {
	var digits strings.Builder
	for _, r := range raw {
		if r >= '0' && r <= '9' {
			digits.WriteRune(r)
		}
	}
	d := digits.String()
	if d == "" {
		return nil
	}
	out := []string{d}
	switch {
	case len(d) == 12:
		out = append(out, "0"+d)
	case len(d) == 13 && d[0] == '0':
		out = append(out, d[1:])
	}
	return out
}

// GetAlbumTracks returns an Arcod album's full tracklist (cached).
func (c *Client) GetAlbumTracks(ctx context.Context, albumID string) ([]TrackItem, error) {
	albumID = strings.TrimSpace(albumID)
	if albumID == "" {
		return nil, errors.New("empty album id")
	}
	if v, ok := c.albumTracks.Load(albumID); ok {
		if e := v.(cachedSearch); time.Now().Before(e.expiresAt) {
			return append([]TrackItem(nil), e.items...), nil
		}
	}

	var resp struct {
		Success bool     `json:"success"`
		Data    rawAlbum `json:"data"`
	}
	u := fmt.Sprintf("%s/api/get-album?album_id=%s", c.BaseURL(), url.QueryEscape(albumID))
	if err := c.withSearchAccount(ctx, func(token string) error {
		return c.getJSON(ctx, u, token, "get-album", &resp)
	}); err != nil {
		return nil, err
	}

	parent := resp.Data
	if idString(parent.ID) == "" {
		parent.ID = albumID
	}
	var items []TrackItem
	for _, raw := range parent.Tracks.Items {
		if it, ok := convertRawTrack(raw, &parent); ok {
			items = append(items, it)
		}
	}
	c.albumTracks.Store(albumID, cachedSearch{items: items, expiresAt: time.Now().Add(albumTracksCacheTTL)})
	return append([]TrackItem(nil), items...), nil
}

// findAlbumIDByUPC resolves a release barcode to an Arcod album id ("" when
// the release isn't in the catalogue). Results, including misses, are cached.
func (c *Client) findAlbumIDByUPC(ctx context.Context, upc string) (string, error) {
	norm := normalizeUPC(upc)
	if norm == "" {
		return "", nil
	}
	if v, ok := c.upcAlbums.Load(norm); ok {
		if e := v.(upcEntry); time.Now().Before(e.expiresAt) {
			return e.albumID, nil
		}
	}

	for _, q := range upcQueries(upc) {
		albums, err := c.SearchAlbums(ctx, q)
		if err != nil {
			return "", err
		}
		for _, a := range albums {
			if normalizeUPC(a.UPC) == norm {
				c.upcAlbums.Store(norm, upcEntry{albumID: a.ID, expiresAt: time.Now().Add(upcCacheTTL)})
				return a.ID, nil
			}
		}
	}
	c.upcAlbums.Store(norm, upcEntry{expiresAt: time.Now().Add(upcNegativeCacheTTL)})
	return "", nil
}

// qualityScore ranks streamable FLAC resolution (bit depth dominates).
func qualityScore(t *TrackItem) int {
	bd, sr := flacResolution(t)
	return bd*1000 + sr
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// pickFromTracklist picks the requested track from the exact release's
// tracklist: ISRC equality first, then disc/track position confirmed by
// duration. Titles are deliberately ignored — this is the cross-script path.
func pickFromTracklist(tracks []TrackItem, q MatchQuery) *TrackItem {
	isrc := normalizeISRC(q.ISRC)
	if isrc != "" {
		var best *TrackItem
		for i := range tracks {
			t := &tracks[i]
			if t.Streamable && t.ISRC == isrc && (best == nil || qualityScore(t) > qualityScore(best)) {
				best = t
			}
		}
		if best != nil {
			return best
		}
	}

	if q.TrackNumber <= 0 {
		return nil
	}
	targetSec := q.DurationMs / 1000
	wantDisc := q.DiscNumber
	if wantDisc <= 0 {
		wantDisc = 1
	}
	var best *TrackItem
	for i := range tracks {
		t := &tracks[i]
		if !t.Streamable || t.TrackNumber != q.TrackNumber {
			continue
		}
		disc := t.DiscNumber
		if disc <= 0 {
			disc = 1
		}
		if disc != wantDisc {
			continue
		}
		if targetSec > 0 && t.Duration > 0 {
			tol := 5
			if pct := targetSec * 3 / 100; pct > tol {
				tol = pct
			}
			if absInt(t.Duration-targetSec) > tol {
				continue
			}
		}
		if best == nil || qualityScore(t) > qualityScore(best) {
			best = t
		}
	}
	return best
}

// pickISRCMatch chooses among ISRC search hits: the recording is identical,
// so prefer the requested release (UPC, then album title), then duration
// agreement, then quality.
func pickISRCMatch(results []TrackItem, q MatchQuery) *TrackItem {
	isrc := normalizeISRC(q.ISRC)
	if isrc == "" {
		return nil
	}
	upc := normalizeUPC(q.UPC)
	targetSec := q.DurationMs / 1000

	var best *TrackItem
	bestScore := -1 << 31
	for i := range results {
		t := &results[i]
		if !t.Streamable || t.ISRC != isrc {
			continue
		}
		score := qualityScore(t)
		if upc != "" && normalizeUPC(t.AlbumUPC) == upc {
			score += 100000
		}
		if q.Album != "" && t.Album != "" && matching.TitlesMatch(q.Album, t.Album) {
			score += 50000
		}
		if q.Artist != "" && trackArtistMatches(q.Artist, t) {
			score += 5000
		}
		if targetSec > 0 && t.Duration > 0 && absInt(t.Duration-targetSec) <= 5 {
			score += 10000
		}
		if best == nil || score > bestScore {
			best, bestScore = t, score
		}
	}
	return best
}

// findByCatalogIDs runs the identifier ladder: UPC (exact release) then ISRC.
// Rate-limit errors propagate (the caller defers and retries); other errors
// are logged and treated as "no identifier match" so metadata matching runs.
func (c *Client) findByCatalogIDs(ctx context.Context, q MatchQuery) (*TrackItem, error) {
	if strings.TrimSpace(q.UPC) != "" {
		albumID, err := c.findAlbumIDByUPC(ctx, q.UPC)
		if err != nil {
			if isRateLimit(err) || ctx.Err() != nil {
				return nil, err
			}
			slog.Warn("arcod: upc lookup failed", "upc", q.UPC, "error", err)
		} else if albumID != "" {
			tracks, err := c.GetAlbumTracks(ctx, albumID)
			if err != nil {
				if isRateLimit(err) || ctx.Err() != nil {
					return nil, err
				}
				slog.Warn("arcod: album tracklist failed", "album_id", albumID, "error", err)
			} else if best := pickFromTracklist(tracks, q); best != nil {
				slog.Info("arcod: matched by UPC", "upc", q.UPC, "album_id", albumID, "title", q.Title, "arcod_title", best.Title)
				return best, nil
			}
		}
	}

	if isrc := normalizeISRC(q.ISRC); isrc != "" {
		results, err := c.Search(ctx, isrc)
		if err != nil {
			if isRateLimit(err) || ctx.Err() != nil {
				return nil, err
			}
			slog.Warn("arcod: isrc search failed", "isrc", isrc, "error", err)
		} else if best := pickISRCMatch(results, q); best != nil {
			slog.Info("arcod: matched by ISRC", "isrc", isrc, "title", q.Title, "arcod_title", best.Title)
			return best, nil
		}
	}
	return nil, nil
}

func isRateLimit(err error) bool {
	var rl *RateLimitError
	return errors.As(err, &rl)
}

// FindBestTrackMatch finds the best Arcod track for the requested metadata.
// Order: catalogue identifiers (UPC → ISRC, language-independent), then the
// relaxed metadata matcher (title/artist/album/duration, with its own
// cross-script album-position fallback).
func (c *Client) FindBestTrackMatch(ctx context.Context, q MatchQuery) (*TrackItem, error) {
	if q.ISRC != "" || q.UPC != "" {
		best, err := c.findByCatalogIDs(ctx, q)
		if err != nil || best != nil {
			return best, err
		}
	}
	return c.findByMetadata(ctx, q)
}
