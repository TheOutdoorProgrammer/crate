package arcod

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestNormalizeIdentifiers(t *testing.T) {
	if got := normalizeISRC(" jp-u90-18-00227 "); got != "JPU901800227" {
		t.Errorf("normalizeISRC = %q", got)
	}
	if normalizeUPC("0197188911638") != normalizeUPC("197188911638") {
		t.Error("12- and 13-digit forms of the same barcode should normalize equal")
	}
	if got := upcQueries("197188911638"); len(got) != 2 || got[1] != "0197188911638" {
		t.Errorf("upcQueries(12-digit) = %v", got)
	}
	if got := upcQueries("0197188911638"); len(got) != 2 || got[1] != "197188911638" {
		t.Errorf("upcQueries(13-digit) = %v", got)
	}
}

// fakeQobuz serves an arcod-like catalogue where everything is in Japanese
// script: text matching against romanized provider metadata cannot succeed,
// only the catalogue identifiers can.
type fakeQobuz struct {
	searches   atomic.Int32
	albumCalls atomic.Int32
	rateLimit  bool
}

func jpTrack(id int, title string, num, dur int, isrc, albumTitle, upc string) map[string]any {
	return map[string]any{
		"id": id, "title": title, "track_number": num, "media_number": 1, "duration": dur,
		"isrc": isrc, "maximum_bit_depth": 24, "maximum_sampling_rate": 96.0, "streamable": true,
		"performer": map[string]any{"name": "米津玄師"},
		"album":     map[string]any{"id": "alb-" + upc, "title": albumTitle, "upc": upc, "artist": map[string]any{"name": "米津玄師"}},
	}
}

func (f *fakeQobuz) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if f.rateLimit {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"retry_after":30}`))
			return
		}
		switch r.URL.Path {
		case "/api/get-music":
			f.searches.Add(1)
			q := r.URL.Query().Get("q")
			data := map[string]any{
				"tracks": map[string]any{"items": []any{}},
				"albums": map[string]any{"items": []any{}},
			}
			switch q {
			case "0197188911638": // album barcode (arcod stores the 13-digit EAN form)
				data["albums"] = map[string]any{"items": []any{
					map[string]any{"id": "jp-album-1", "title": "馬と鹿", "upc": "0197188911638", "tracks_count": 2,
						"artist": map[string]any{"name": "米津玄師"}},
				}}
			case "JPU901900001": // ISRC: single + compilation carrying the same recording
				data["tracks"] = map[string]any{"items": []any{
					jpTrack(901, "馬と鹿", 1, 260, "JPU901900001", "馬と鹿", "4547366000001"),
					jpTrack(902, "馬と鹿", 7, 260, "JPU901900001", "ベスト", "4547366000002"),
				}}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": data})
		case "/api/get-album":
			f.albumCalls.Add(1)
			if r.URL.Query().Get("album_id") != "jp-album-1" {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{
				"id": "jp-album-1", "title": "馬と鹿", "upc": "0197188911638",
				"artist": map[string]any{"name": "米津玄師"},
				"tracks": map[string]any{"items": []any{
					// album tracklist entries omit the per-track album object
					map[string]any{"id": 801, "title": "馬と鹿", "track_number": 1, "media_number": 1, "duration": 260,
						"isrc": "JPU901900001", "maximum_bit_depth": 24, "maximum_sampling_rate": 96.0, "streamable": true,
						"performer": map[string]any{"name": "米津玄師"}},
					map[string]any{"id": 802, "title": "でしょましょ", "track_number": 2, "media_number": 1, "duration": 190,
						"isrc": "JPU901900002", "maximum_bit_depth": 24, "maximum_sampling_rate": 96.0, "streamable": true,
						"performer": map[string]any{"name": "米津玄師"}},
				}},
			}})
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}
}

func newFakeClient(t *testing.T, f *fakeQobuz) *Client {
	ts := httptest.NewServer(f.handler(t))
	t.Cleanup(ts.Close)
	t.Setenv("CRATE_ARCOD_URL", ts.URL)
	c := NewClient(nil, "")
	c.SetHTTPClient(ts.Client())
	return c
}

func TestFindBestTrackMatch_UPCPositionCrossScript(t *testing.T) {
	f := &fakeQobuz{}
	c := newFakeClient(t, f)

	// Romanized provider metadata, 12-digit UPC, no ISRC.
	q := MatchQuery{
		Artist: "Kenshi Yonezu", Title: "Deshomasho", Album: "Uma to Shika",
		TrackNumber: 2, DiscNumber: 1, DurationMs: 191_000, UPC: "197188911638",
	}
	got, err := c.FindBestTrackMatch(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.ID != 802 {
		t.Fatalf("expected track 802 via UPC + position, got %+v", got)
	}
	if got.Album != "馬と鹿" || got.AlbumUPC != "0197188911638" {
		t.Errorf("tracklist entries should inherit album context, got album=%q upc=%q", got.Album, got.AlbumUPC)
	}

	// A second track from the same album is served from cache: no new HTTP calls.
	searches, albums := f.searches.Load(), f.albumCalls.Load()
	q.TrackNumber, q.Title, q.DurationMs = 1, "Uma to Shika", 260_000
	got, err = c.FindBestTrackMatch(context.Background(), q)
	if err != nil || got == nil || got.ID != 801 {
		t.Fatalf("expected track 801, got %+v err=%v", got, err)
	}
	if f.searches.Load() != searches || f.albumCalls.Load() != albums {
		t.Errorf("same-album lookup should hit cache (searches %d→%d, album calls %d→%d)",
			searches, f.searches.Load(), albums, f.albumCalls.Load())
	}
}

func TestFindBestTrackMatch_UPCPrefersISRCOverPosition(t *testing.T) {
	c := newFakeClient(t, &fakeQobuz{})
	// Wrong track number but correct ISRC: the ISRC wins inside the release.
	got, err := c.FindBestTrackMatch(context.Background(), MatchQuery{
		Artist: "Kenshi Yonezu", Title: "Uma to Shika", TrackNumber: 2, DurationMs: 191_000,
		UPC: "0197188911638", ISRC: "JPU901900001",
	})
	if err != nil || got == nil || got.ID != 801 {
		t.Fatalf("expected ISRC match 801, got %+v err=%v", got, err)
	}
}

func TestFindBestTrackMatch_UPCPositionRejectsDurationMismatch(t *testing.T) {
	c := newFakeClient(t, &fakeQobuz{})
	// Position 2 exists but is 190s; a 240s target must not be accepted.
	got, err := c.FindBestTrackMatch(context.Background(), MatchQuery{
		Artist: "Kenshi Yonezu", Title: "Something Else", TrackNumber: 2, DurationMs: 240_000,
		UPC: "197188911638",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got != nil {
		t.Fatalf("expected no match on duration mismatch, got %+v", got)
	}
}

func TestFindBestTrackMatch_ISRCSearchPrefersRequestedRelease(t *testing.T) {
	c := newFakeClient(t, &fakeQobuz{})
	// Unknown UPC (not in catalogue) → ISRC search; both hits share the
	// recording, the album-title match picks the compilation the user wants.
	got, err := c.FindBestTrackMatch(context.Background(), MatchQuery{
		Artist: "Kenshi Yonezu", Title: "Uma to Shika", Album: "ベスト", DurationMs: 260_000,
		UPC: "999999999999", ISRC: "jpu901900001",
	})
	if err != nil || got == nil || got.ID != 902 {
		t.Fatalf("expected compilation track 902, got %+v err=%v", got, err)
	}

	// Without an album hint the UPC-less ISRC lookup still resolves.
	got, err = c.FindBestTrackMatch(context.Background(), MatchQuery{
		Artist: "Kenshi Yonezu", Title: "Uma to Shika", ISRC: "JPU901900001",
	})
	if err != nil || got == nil || got.ISRC != "JPU901900001" {
		t.Fatalf("expected an ISRC match, got %+v err=%v", got, err)
	}
}

func TestFindBestTrackMatch_CatalogRateLimitPropagates(t *testing.T) {
	c := newFakeClient(t, &fakeQobuz{rateLimit: true})
	_, err := c.FindBestTrackMatch(context.Background(), MatchQuery{
		Artist: "Kenshi Yonezu", Title: "Uma to Shika", UPC: "197188911638",
	})
	var rl *RateLimitError
	if !errors.As(err, &rl) {
		t.Fatalf("expected RateLimitError so the downloader defers, got %v", err)
	}
}
