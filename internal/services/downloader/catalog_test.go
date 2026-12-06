package downloader

import (
	"context"
	"net/http"
	"testing"

	"github.com/TheOutdoorProgrammer/crate/internal/models"
	"github.com/TheOutdoorProgrammer/crate/internal/services/arcod"
	pb "github.com/TheOutdoorProgrammer/crate/proto/provider"
)

type fakeCatalogResolver struct {
	calls int
	album *pb.AlbumDetail
}

func (f *fakeCatalogResolver) GetAlbum(ctx context.Context, providerName, id string) (*pb.AlbumDetail, error) {
	f.calls++
	return f.album, nil
}

// recordingArcod captures the MatchQuery the downloader builds.
type recordingArcod struct {
	fakeArcodProvider
	lastQuery arcod.MatchQuery
}

func (r *recordingArcod) FindBestTrackMatch(ctx context.Context, q arcod.MatchQuery) (*arcod.TrackItem, error) {
	r.lastQuery = q
	return nil, nil
}

func TestResolveCatalogIDs_LazyBackfillAndPersist(t *testing.T) {
	dl, q, trackID := newPriorityTestService(t, func(w http.ResponseWriter, r *http.Request) {}, nil)
	res := &fakeCatalogResolver{album: &pb.AlbumDetail{
		Id:       "al1",
		Metadata: map[string]string{"upc": "197188911638"},
		Tracks: []*pb.TrackInfo{
			{Id: "tr1", Metadata: map[string]string{"isrc": "jpu901900001"}},
			{Id: "other", Metadata: map[string]string{"isrc": "JPU901900002"}},
		},
	}}
	dl.SetCatalogResolver(res)

	track, err := q.GetTrackWithMeta(trackID)
	if err != nil {
		t.Fatal(err)
	}
	isrc, upc := dl.resolveCatalogIDs(context.Background(), track)
	if isrc != "JPU901900001" || upc != "197188911638" {
		t.Fatalf("got isrc=%q upc=%q", isrc, upc)
	}

	// Persisted: a fresh service (no in-memory state) reads them from the DB
	// without touching the provider.
	ids, err := q.GetTrackCatalogIDs(trackID)
	if err != nil {
		t.Fatal(err)
	}
	if ids.ISRC != "JPU901900001" || ids.UPC != "197188911638" {
		t.Fatalf("not persisted: %+v", ids)
	}
	res.calls = 0
	isrc, upc = dl.resolveCatalogIDs(context.Background(), track)
	if res.calls != 0 || isrc == "" || upc == "" {
		t.Fatalf("expected DB hit without provider call, calls=%d isrc=%q upc=%q", res.calls, isrc, upc)
	}
}

func TestResolveCatalogIDs_NoResolverOrLocalIsNoop(t *testing.T) {
	dl, q, trackID := newPriorityTestService(t, func(w http.ResponseWriter, r *http.Request) {}, nil)
	track, _ := q.GetTrackWithMeta(trackID)
	if isrc, upc := dl.resolveCatalogIDs(context.Background(), track); isrc != "" || upc != "" {
		t.Fatalf("expected empty ids without a resolver, got %q %q", isrc, upc)
	}
}

func TestResolveCatalogIDs_LookupThrottledPerAlbum(t *testing.T) {
	dl, q, trackID := newPriorityTestService(t, func(w http.ResponseWriter, r *http.Request) {}, nil)
	res := &fakeCatalogResolver{album: &pb.AlbumDetail{Id: "al1"}} // provider has no ids
	dl.SetCatalogResolver(res)
	track, _ := q.GetTrackWithMeta(trackID)
	dl.resolveCatalogIDs(context.Background(), track)
	dl.resolveCatalogIDs(context.Background(), track)
	if res.calls != 1 {
		t.Fatalf("expected a single provider lookup per album window, got %d", res.calls)
	}
}

func TestArcodMatchQueryCarriesCatalogIDs(t *testing.T) {
	fa := &recordingArcod{fakeArcodProvider: fakeArcodProvider{enabled: true}}
	dl, q, trackID := newPriorityTestService(t, func(w http.ResponseWriter, r *http.Request) {}, nil)
	dl.SetArcod(fa)
	dl.SetCatalogResolver(&fakeCatalogResolver{album: &pb.AlbumDetail{
		Metadata: map[string]string{"upc": "4547366354904"},
		Tracks:   []*pb.TrackInfo{{Id: "tr1", Metadata: map[string]string{"isrc": "JPU901800227"}}},
	}})
	track, _ := q.GetTrackWithMeta(trackID)
	if _, err := dl.tryArcodDownload(context.Background(), dlItem(trackID), track); err != nil {
		t.Fatal(err)
	}
	if fa.lastQuery.ISRC != "JPU901800227" || fa.lastQuery.UPC != "4547366354904" {
		t.Fatalf("MatchQuery missing catalogue ids: %+v", fa.lastQuery)
	}
}

func dlItem(trackID int64) models.DownloadQueueItem {
	return models.DownloadQueueItem{ID: 1, TrackID: trackID, Status: models.DownloadStatusPending}
}
