package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/TheOutdoorProgrammer/crate/internal/db"
	"github.com/TheOutdoorProgrammer/crate/internal/language"
	"github.com/TheOutdoorProgrammer/crate/internal/library"
	"github.com/TheOutdoorProgrammer/crate/internal/models"
	"github.com/TheOutdoorProgrammer/crate/internal/naming"
	"github.com/TheOutdoorProgrammer/crate/internal/provider"
	"github.com/TheOutdoorProgrammer/crate/internal/releasedate"
	"github.com/TheOutdoorProgrammer/crate/internal/services/arcod"
	"github.com/TheOutdoorProgrammer/crate/internal/services/downloader"
	"github.com/TheOutdoorProgrammer/crate/internal/services/reject"
	pb "github.com/TheOutdoorProgrammer/crate/proto/provider"
)

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func parseID(r *http.Request) (int64, error) {
	return strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
}

// Status & Background Task Tracking

type BackgroundTask struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	Title     string `json:"title"`
	Detail    string `json:"detail"`
	Current   int    `json:"current"`
	Total     int    `json:"total"`
	EntityID  int64  `json:"entity_id"`
	StartedAt string `json:"started_at"`
}

func (s *Server) startTask(id, kind, title, detail string, total int, entityID int64) {
	s.tasksMu.Lock()
	defer s.tasksMu.Unlock()
	if s.tasks == nil {
		s.tasks = make(map[string]*BackgroundTask)
	}
	s.tasks[id] = &BackgroundTask{
		ID:        id,
		Kind:      kind,
		Title:     title,
		Detail:    detail,
		Total:     total,
		EntityID:  entityID,
		StartedAt: time.Now().UTC().Format(time.RFC3339),
	}
}

// tryStartTask registers a background task only if no task with the same id is currently active.
func (s *Server) tryStartTask(id, kind, title, detail string, total int, entityID int64) bool {
	s.tasksMu.Lock()
	defer s.tasksMu.Unlock()
	if s.tasks == nil {
		s.tasks = make(map[string]*BackgroundTask)
	}
	if _, exists := s.tasks[id]; exists {
		return false
	}
	s.tasks[id] = &BackgroundTask{
		ID:        id,
		Kind:      kind,
		Title:     title,
		Detail:    detail,
		Total:     total,
		EntityID:  entityID,
		StartedAt: time.Now().UTC().Format(time.RFC3339),
	}
	return true
}

func (s *Server) updateTask(id string, current int, detail string) {
	s.tasksMu.Lock()
	defer s.tasksMu.Unlock()
	if t, ok := s.tasks[id]; ok {
		t.Current = current
		if detail != "" {
			t.Detail = detail
		}
	}
}

func (s *Server) finishTask(id string) {
	s.tasksMu.Lock()
	defer s.tasksMu.Unlock()
	delete(s.tasks, id)
	delete(s.taskCancels, id)
}

func (s *Server) cancelTask(id string) bool {
	s.tasksMu.Lock()
	cancel, ok := s.taskCancels[id]
	if ok {
		delete(s.tasks, id)
		delete(s.taskCancels, id)
	}
	s.tasksMu.Unlock()
	if ok && cancel != nil {
		cancel()
		return true
	}
	return false
}

func (s *Server) cancelAllSyncTasks() int {
	s.tasksMu.Lock()
	cancels := make([]context.CancelFunc, 0)
	for id, t := range s.tasks {
		if t.Kind == "sync_artist" || strings.HasPrefix(id, "sync-artist-") {
			if c, ok := s.taskCancels[id]; ok && c != nil {
				cancels = append(cancels, c)
			}
			delete(s.tasks, id)
			delete(s.taskCancels, id)
		}
	}
	s.tasksMu.Unlock()
	for _, c := range cancels {
		c()
	}
	return len(cancels)
}

func (s *Server) listTasks() []BackgroundTask {
	s.tasksMu.Lock()
	defer s.tasksMu.Unlock()
	out := make([]BackgroundTask, 0, len(s.tasks))
	for _, t := range s.tasks {
		out = append(out, *t)
	}
	return out
}

func (s *Server) recordActivity(action, entityType string, entityID int64, details string) {
	if s.activityLog != nil {
		s.activityLog.Record(action, entityType, entityID, details)
	}
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	summary, err := s.queries.GetStatusSummary()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load status")
		return
	}
	dls := summary.DownloadsByStatus
	pending := dls[string(models.DownloadStatusPending)]
	searching := dls[string(models.DownloadStatusSearching)]
	downloading := dls[string(models.DownloadStatusDownloading)]
	organizing := dls[string(models.DownloadStatusOrganizing)]
	failed := dls[string(models.DownloadStatusFailed)]
	complete := dls[string(models.DownloadStatusComplete)]
	paused := dls[string(models.DownloadStatusPaused)]
	active := searching + downloading

	downloadsPaused := false
	if v, err := s.queries.GetSetting("downloads_paused"); err == nil && v == "true" {
		downloadsPaused = true
	}
	syncPaused := false
	if v, err := s.queries.GetSetting("sync_discography_paused"); err == nil && v == "true" {
		syncPaused = true
	}

	unlinkedArtists := summary.ArtistsByProvider[provider.LocalProvider]
	orphanedArtists := 0
	for p, n := range summary.ArtistsByProvider {
		if !s.providers.IsHealthy(p) {
			orphanedArtists += n
		}
	}
	totalTracks := summary.TotalTracks
	ownedTracks := summary.OwnedTracks
	artistsCount := summary.ArtistsCount
	wantedTracks := summary.WantedTracks

	unhealthyProviders := 0
	for _, p := range s.providers.ListProviders() {
		if !p.Healthy {
			unhealthyProviders++
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":                "ok",
		"version":               s.version,
		"artists_count":         artistsCount,
		"total_tracks":          totalTracks,
		"owned_tracks":          ownedTracks,
		"wanted_tracks":         wantedTracks,
		"pending_downloads":     pending,
		"active_downloads":      active,
		"searching_downloads":   searching,
		"downloading_downloads": downloading,
		"organizing_downloads":  organizing,
		"failed_downloads":      failed,
		"complete_downloads":    complete,
		"paused_downloads":      paused,
		"downloads_paused":      downloadsPaused,
		"sync_paused":           syncPaused,
		"unlinked_artists":      unlinkedArtists,
		"orphaned_artists":      orphanedArtists,
		"unhealthy_providers":   unhealthyProviders,
		"import_status":         s.importer.Status(),
		"active_tasks":          s.listTasks(),
	})
}

// Search

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query().Get("q")
	if query == "" {
		writeError(w, http.StatusBadRequest, "query parameter 'q' is required")
		return
	}

	var limit, offset int32 = 25, 0
	if l := r.URL.Query().Get("limit"); l != "" {
		fmt.Sscanf(l, "%d", &limit)
	}
	if o := r.URL.Query().Get("offset"); o != "" {
		fmt.Sscanf(o, "%d", &offset)
	}

	providerName := r.URL.Query().Get("provider")
	var result *provider.SearchResult
	var err error
	if providerName != "" {
		result, err = s.providers.SearchWithProvider(r.Context(), providerName, query, limit, offset)
	} else {
		result, err = s.providers.Search(r.Context(), query, limit, offset)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "search failed")
		return
	}

	writeJSON(w, http.StatusOK, result)
}

func (s *Server) handleLibrarySearch(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query().Get("q")
	if query == "" {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	results, err := s.queries.SearchLibrary(query, 50)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "library search failed")
		return
	}
	if results == nil {
		results = []db.LibrarySearchResult{}
	}
	writeJSON(w, http.StatusOK, results)
}

func (s *Server) handleBrowseArtistTrackSearch(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	query := r.URL.Query().Get("q")
	if query == "" {
		writeJSON(w, http.StatusOK, map[string]any{"tracks": []any{}})
		return
	}
	providerName := r.URL.Query().Get("provider")
	if providerName == "" {
		providerName = s.providers.Primary()
	}
	result, err := s.providers.SearchArtistTracks(r.Context(), providerName, id, query, 50)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "track search failed")
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// Browse

func (s *Server) handleBrowseArtist(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	primary := r.URL.Query().Get("provider")
	if primary == "" {
		primary = s.providers.Primary()
	}

	artist, err := s.providers.GetArtist(r.Context(), primary, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to browse artist")
		return
	}

	albums, err := s.providers.GetArtistAlbums(r.Context(), primary, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to get artist albums")
		return
	}

	watchedAlbumIDs := []string{}
	existing, _ := s.queries.FindArtistByProvider(primary, id)
	if existing != nil {
		dbAlbums, _ := s.queries.ListAlbumsByArtist(existing.ID)
		for _, a := range dbAlbums {
			watchedAlbumIDs = append(watchedAlbumIDs, a.ProviderID)
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"id":                artist.Id,
		"name":              artist.Name,
		"image_url":         artist.ImageUrl,
		"metadata":          artist.Metadata,
		"album_count":       len(albums.Albums),
		"albums":            albums.Albums,
		"watched_album_ids": watchedAlbumIDs,
		"artist_watched":    existing != nil && existing.Status == models.ArtistStatusWatched,
	})
}

func (s *Server) handleBrowseAlbum(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	primary := r.URL.Query().Get("provider")
	if primary == "" {
		primary = s.providers.Primary()
	}

	album, err := s.providers.GetAlbum(r.Context(), primary, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to browse album")
		return
	}

	existingAlbum, _ := s.queries.FindAlbumByProvider(primary, id)
	watchedTrackIDs := []string{}
	if existingAlbum != nil {
		tracks, _ := s.queries.ListTracksByAlbum(existingAlbum.ID)
		for _, t := range tracks {
			watchedTrackIDs = append(watchedTrackIDs, t.ProviderID)
		}
	}

	albumWatched := existingAlbum != nil && len(album.Tracks) > 0 && len(watchedTrackIDs) >= len(album.Tracks)

	var libraryID *int64
	if existingAlbum != nil {
		libraryID = &existingAlbum.ID
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"id":                album.Id,
		"title":             album.Title,
		"artist_name":       album.ArtistName,
		"year":              album.Year,
		"cover_url":         album.CoverUrl,
		"tracks":            album.Tracks,
		"metadata":          album.Metadata,
		"album_watched":     albumWatched,
		"watched_track_ids": watchedTrackIDs,
		"library_id":        libraryID,
	})
}

// Watch

func cleanLanguages(langs []string) []string {
	if langs == nil {
		return []string{}
	}
	var cleaned []string
	for _, l := range langs {
		norm := language.Normalize(l)
		if norm != "" && norm != language.All {
			cleaned = append(cleaned, norm)
		}
	}
	if cleaned == nil {
		return []string{}
	}
	return cleaned
}

func (s *Server) handleWatchArtist(w http.ResponseWriter, r *http.Request) {
	providerID := chi.URLParam(r, "id")

	var req struct {
		WatchNewReleases bool     `json:"watch_new_releases"`
		Provider         string   `json:"provider,omitempty"`
		Languages        []string `json:"languages,omitempty"`
	}
	json.NewDecoder(r.Body).Decode(&req)

	primary := req.Provider
	if primary == "" {
		primary = s.providers.Primary()
	}

	existing, _ := s.queries.FindArtistByProvider(primary, providerID)

	var artistDetail *pb.ArtistDetail
	var albumList *pb.AlbumList
	var err error
	if existing != nil {
		// Re-watching an existing artist should fetch fresh provider data rather than stale cache.
		artistDetail, err = s.providers.GetArtistFresh(r.Context(), primary, providerID)
		if err == nil {
			albumList, err = s.providers.GetArtistAlbumsFresh(r.Context(), primary, providerID)
		}
	} else {
		artistDetail, err = s.providers.GetArtist(r.Context(), primary, providerID)
		if err == nil {
			albumList, err = s.providers.GetArtistAlbums(r.Context(), primary, providerID)
		}
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to fetch artist metadata")
		return
	}

	if existing != nil {
		if err := s.queries.UpdateArtistStatus(existing.ID, models.ArtistStatusWatched); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to update artist status")
			return
		}
		_ = s.queries.UpdateArtistMeta(existing.ID, artistDetail.Name, strPtrOrNil(artistDetail.ImageUrl))
		if req.WatchNewReleases {
			if err := s.queries.SetArtistWatchNewReleases(existing.ID, true); err != nil {
				writeError(w, http.StatusInternalServerError, "failed to update new releases setting")
				return
			}
		}
		if req.Languages != nil {
			cleaned := cleanLanguages(req.Languages)
			_ = s.queries.UpdateArtistLanguages(existing.ID, cleaned)
			existing.Languages = cleaned
		}

		albums := albumList.Albums
		s.recordActivity("artist_watched", "artist", existing.ID,
			fmt.Sprintf("Started watching full discography for %s (%d releases)", existing.Name, len(albums)))
		taskID := fmt.Sprintf("sync-artist-%d", existing.ID)
		if s.tryStartTask(
			taskID,
			"sync_artist",
			fmt.Sprintf("Syncing discography: %s", existing.Name),
			fmt.Sprintf("Preparing %d releases...", len(albums)),
			len(albums),
			existing.ID,
		) {
			s.bgWork.Add(1)
			go func() {
				defer s.bgWork.Done()
				s.saveAlbumsWithOptions(primary, existing.ID, albums, true)
			}()
		}

		writeJSON(w, http.StatusOK, existing)
		return
	}

	imgURL := artistDetail.ImageUrl
	artist := &models.Artist{
		Name:       artistDetail.Name,
		Provider:   primary,
		ProviderID: providerID,
		ImageURL:   strPtrOrNil(imgURL),
		Status:     models.ArtistStatusWatched,
		Languages:  cleanLanguages(req.Languages),
	}
	if req.WatchNewReleases {
		artist.WatchNewReleases = true
		ts := time.Now().UTC().Format(time.RFC3339)
		artist.WatchNewReleasesSince = &ts
	}
	if err := s.queries.CreateArtist(artist); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save artist")
		return
	}

	albums := albumList.Albums
	s.recordActivity("artist_watched", "artist", artist.ID,
		fmt.Sprintf("Added %s to library (%d releases)", artist.Name, len(albums)))
	taskID := fmt.Sprintf("sync-artist-%d", artist.ID)
	if s.tryStartTask(
		taskID,
		"sync_artist",
		fmt.Sprintf("Syncing discography: %s", artist.Name),
		fmt.Sprintf("Preparing %d releases...", len(albums)),
		len(albums),
		artist.ID,
	) {
		s.bgWork.Add(1)
		go func() {
			defer s.bgWork.Done()
			s.saveAlbumsWithOptions(primary, artist.ID, albums, false)
		}()
	}

	writeJSON(w, http.StatusCreated, artist)
}

func (s *Server) handleSyncArtist(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}

	artist, err := s.queries.GetArtist(id)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "artist not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to get artist")
		return
	}
	if artist.Provider == provider.LocalProvider {
		writeError(w, http.StatusBadRequest, "artist is not linked to a metadata provider")
		return
	}
	if !s.providers.HasProvider(artist.Provider) {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("provider %q is not configured", artist.Provider))
		return
	}

	if artist.SyncPaused {
		writeError(w, http.StatusConflict, "artist discography sync is paused; resume sync first")
		return
	}
	if s.queries != nil {
		if v, err := s.queries.GetSetting("sync_discography_paused"); err == nil && v == "true" {
			writeError(w, http.StatusConflict, "discography sync is paused globally; resume all sync first")
			return
		}
	}

	if !s.syncArtistAsync(artist, true) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "already_syncing"})
		return
	}

	writeJSON(w, http.StatusAccepted, map[string]string{"status": "syncing"})
}

func (s *Server) handlePauseArtistSync(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}

	artist, err := s.queries.GetArtist(id)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "artist not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to get artist")
		return
	}

	if err := s.queries.SetArtistSyncPaused(id, true); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to pause artist sync")
		return
	}

	taskID := fmt.Sprintf("sync-artist-%d", id)
	s.cancelTask(taskID)

	s.recordActivity("artist_sync_paused", "artist", id, fmt.Sprintf("Paused discography sync for %s", artist.Name))
	writeJSON(w, http.StatusOK, map[string]any{
		"status":      "sync_paused",
		"artist_id":   id,
		"sync_paused": true,
	})
}

func (s *Server) handleResumeArtistSync(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}

	artist, err := s.queries.GetArtist(id)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "artist not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to get artist")
		return
	}

	if err := s.queries.SetArtistSyncPaused(id, false); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to resume artist sync")
		return
	}

	s.recordActivity("artist_sync_resumed", "artist", id, fmt.Sprintf("Resumed discography sync for %s", artist.Name))
	writeJSON(w, http.StatusOK, map[string]any{
		"status":      "sync_resumed",
		"artist_id":   id,
		"sync_paused": false,
	})
}

func (s *Server) handlePauseAllSync(w http.ResponseWriter, r *http.Request) {
	if err := s.queries.SetSetting("sync_discography_paused", "true"); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to pause discography sync")
		return
	}

	cancelled := s.cancelAllSyncTasks()
	s.recordActivity("all_sync_paused", "library", 0, "Paused discography sync globally")
	writeJSON(w, http.StatusOK, map[string]any{
		"status":    "all_sync_paused",
		"cancelled": cancelled,
	})
}

func (s *Server) handleResumeAllSync(w http.ResponseWriter, r *http.Request) {
	if err := s.queries.SetSetting("sync_discography_paused", "false"); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to resume discography sync")
		return
	}

	s.recordActivity("all_sync_resumed", "library", 0, "Resumed discography sync globally")
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "all_sync_resumed",
	})
}

func (s *Server) handleSyncAllArtists(w http.ResponseWriter, r *http.Request) {
	if s.queries != nil {
		if v, err := s.queries.GetSetting("sync_discography_paused"); err == nil && v == "true" {
			writeJSON(w, http.StatusOK, map[string]any{
				"status":  "all_sync_paused",
				"started": 0,
				"message": "Discography sync is paused globally. Resume sync first.",
			})
			return
		}
	}

	artists, err := s.queries.ListArtists()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list artists")
		return
	}

	started := 0
	for i := range artists {
		a := &artists[i]
		if a.SyncPaused {
			continue
		}
		if a.Provider == provider.LocalProvider || !s.providers.HasProvider(a.Provider) {
			continue
		}
		if a.Status != models.ArtistStatusWatched && !a.WatchNewReleases {
			continue
		}
		if s.syncArtistAsync(a, true) {
			started++
		}
	}

	writeJSON(w, http.StatusAccepted, map[string]any{
		"status":  "syncing",
		"started": started,
	})
}

func (s *Server) syncArtistAsync(artist *models.Artist, skipCache bool) bool {
	taskID := fmt.Sprintf("sync-artist-%d", artist.ID)
	ctx, cancel := context.WithCancel(context.Background())
	s.tasksMu.Lock()
	if s.tasks == nil {
		s.tasks = make(map[string]*BackgroundTask)
	}
	if s.taskCancels == nil {
		s.taskCancels = make(map[string]context.CancelFunc)
	}
	if _, exists := s.tasks[taskID]; exists {
		s.tasksMu.Unlock()
		cancel()
		return false
	}
	s.tasks[taskID] = &BackgroundTask{
		ID:        taskID,
		Kind:      "sync_artist",
		Title:     fmt.Sprintf("Syncing metadata: %s", artist.Name),
		Detail:    fmt.Sprintf("Fetching latest releases from %s...", artist.Provider),
		Total:     0,
		EntityID:  artist.ID,
		StartedAt: time.Now().UTC().Format(time.RFC3339),
	}
	s.taskCancels[taskID] = cancel
	s.tasksMu.Unlock()

	artistCopy := *artist
	s.bgWork.Add(1)
	go func() {
		defer s.bgWork.Done()
		defer cancel()
		defer s.finishTask(taskID)

		if ctx.Err() != nil {
			return
		}

		var artistDetail *pb.ArtistDetail
		var albumList *pb.AlbumList
		var err error
		if skipCache {
			artistDetail, err = s.providers.GetArtistFresh(ctx, artistCopy.Provider, artistCopy.ProviderID)
			if err == nil {
				_ = s.queries.UpdateArtistMeta(artistCopy.ID, artistDetail.Name, strPtrOrNil(artistDetail.ImageUrl))
			}
			albumList, err = s.providers.GetArtistAlbumsFresh(ctx, artistCopy.Provider, artistCopy.ProviderID)
		} else {
			artistDetail, err = s.providers.GetArtist(ctx, artistCopy.Provider, artistCopy.ProviderID)
			if err == nil {
				_ = s.queries.UpdateArtistMeta(artistCopy.ID, artistDetail.Name, strPtrOrNil(artistDetail.ImageUrl))
			}
			albumList, err = s.providers.GetArtistAlbums(ctx, artistCopy.Provider, artistCopy.ProviderID)
		}
		if err != nil {
			slog.Error("sync artist: fetch discography", "artist_id", artistCopy.ID, "provider", artistCopy.Provider, "error", err)
			return
		}
		if ctx.Err() != nil {
			return
		}

		// Reload artist so language/status/watch_new_releases_since reflect latest DB state.
		freshArtist, err := s.queries.GetArtist(artistCopy.ID)
		if err != nil || freshArtist == nil {
			freshArtist = &artistCopy
		}

		albums := s.filterAlbumsForSync(freshArtist, albumList.Albums)
		s.startTask(
			taskID,
			"sync_artist",
			fmt.Sprintf("Syncing discography: %s", freshArtist.Name),
			fmt.Sprintf("Checking %d releases...", len(albums)),
			len(albums),
			freshArtist.ID,
		)
		s.processArtistAlbums(ctx, freshArtist.Provider, freshArtist.ID, freshArtist.Name, albums, skipCache, taskID)
	}()
	return true
}

// filterAlbumsForSync ensures full-discography ("watched") artists receive all releases
// while partial/owned artists only update existing albums and (if WatchNewReleases is on)
// newly released albums on or after WatchNewReleasesSince.
func (s *Server) filterAlbumsForSync(artist *models.Artist, albums []*pb.AlbumSummary) []*pb.AlbumSummary {
	if artist.Status == models.ArtistStatusWatched {
		return albums
	}
	var sinceTime time.Time
	if artist.WatchNewReleases && artist.WatchNewReleasesSince != nil {
		sinceTime, _ = time.Parse(time.RFC3339, *artist.WatchNewReleasesSince)
	}
	var filtered []*pb.AlbumSummary
	for _, pa := range albums {
		if existing, _ := s.queries.FindAlbumByProvider(artist.Provider, pa.Id); existing != nil {
			filtered = append(filtered, pa)
			continue
		}
		if artist.WatchNewReleases && (sinceTime.IsZero() || releasedate.IsOnOrAfter(pa.Metadata["release_date"], sinceTime)) {
			filtered = append(filtered, pa)
		}
	}
	return filtered
}

func (s *Server) saveAlbumsFromProvider(providerName string, artistID int64, albums []*pb.AlbumSummary) {
	s.saveAlbumsWithOptions(providerName, artistID, albums, false)
}

func (s *Server) saveAlbumsWithOptions(providerName string, artistID int64, albums []*pb.AlbumSummary, skipCache bool) {
	ctx := context.Background()
	taskID := fmt.Sprintf("sync-artist-%d", artistID)
	artistName := fmt.Sprintf("Artist #%d", artistID)
	if a, err := s.queries.GetArtist(artistID); err == nil && a != nil {
		artistName = a.Name
	}
	s.startTask(taskID, "sync_artist", fmt.Sprintf("Syncing discography: %s", artistName), "Starting...", len(albums), artistID)
	defer s.finishTask(taskID)

	s.processArtistAlbums(ctx, providerName, artistID, artistName, albums, skipCache, taskID)
}

func (s *Server) processArtistAlbums(ctx context.Context, providerName string, artistID int64, artistName string, albums []*pb.AlbumSummary, skipCache bool, taskID string) {
	for i, pa := range albums {
		if ctx.Err() != nil {
			slog.Info("sync artist: cancelled", "artist_id", artistID)
			return
		}
		s.updateTask(taskID, i+1, fmt.Sprintf("Fetching release %d of %d: %s", i+1, len(albums), pa.Title))
		if existingAlbum, _ := s.queries.FindAlbumByProvider(providerName, pa.Id); existingAlbum != nil {
			_ = s.queries.UpdateAlbumMeta(existingAlbum.ID, pa.Title, intPtrOrNil(int(pa.Year)), strPtrOrNil(pa.CoverUrl), pa.RecordType)
			if existingAlbum.Status != models.AlbumStatusIgnored {
				s.syncAlbumTracks(ctx, providerName, existingAlbum)
			}
			continue
		}
		s.saveAlbumFromProviderWithOptions(ctx, providerName, artistID, pa, skipCache)
	}
	if len(albums) > 0 {
		s.recordActivity("discography_synced", "artist", artistID,
			fmt.Sprintf("Synced discography for %s (%d releases)", artistName, len(albums)))
	}
}

func (s *Server) syncAlbumTracks(ctx context.Context, providerName string, album *models.Album) {
	existingTracks, _ := s.queries.ListTracksByAlbum(album.ID)
	var albumDetail *pb.AlbumDetail
	var err error
	// Bypass cache if the album has 0 tracks so previously failed fetches heal immediately.
	if len(existingTracks) == 0 {
		albumDetail, err = s.providers.GetAlbumFresh(ctx, providerName, album.ProviderID)
	} else {
		albumDetail, err = s.providers.GetAlbum(ctx, providerName, album.ProviderID)
	}
	if err != nil {
		return
	}
	for _, pt := range albumDetail.Tracks {
		if _, err := s.queries.FindTrackByProvider(providerName, pt.Id); err == nil {
			continue
		}
		s.queries.CreateTrack(&models.Track{
			AlbumID:     album.ID,
			Title:       pt.Title,
			TrackNumber: int(pt.TrackNumber),
			DiscNumber:  int(pt.DiscNumber),
			DurationMs:  int(pt.DurationMs),
			Provider:    providerName,
			ProviderID:  pt.Id,
			Status:      models.TrackStatusWanted,
		})
	}
}

func (s *Server) languageResolver() *language.Resolver {
	if s.langResolver != nil {
		return s.langResolver
	}
	var cacheStore language.CacheStore
	if s.cache != nil {
		cacheStore = s.cache
	}
	var settingsReader language.SettingsReader
	if s.queries != nil {
		settingsReader = s.queries
	}
	return language.NewResolver(cacheStore, settingsReader)
}

func (s *Server) saveAlbumFromProvider(ctx context.Context, providerName string, artistID int64, pa *pb.AlbumSummary) {
	s.saveAlbumFromProviderWithOptions(ctx, providerName, artistID, pa, false)
}

func (s *Server) saveAlbumFromProviderWithOptions(ctx context.Context, providerName string, artistID int64, pa *pb.AlbumSummary, skipCache bool) {
	artist, _ := s.queries.GetArtist(artistID)
	albumStatus := models.AlbumStatusWatched
	trackStatus := models.TrackStatusWanted
	resolver := s.languageResolver()

	if artist != nil && !language.IsAllLanguages(artist.Languages) {
		if allowed, _ := resolver.MatchesSummary(artist.Languages, pa.Title, pa.Metadata); !allowed {
			albumStatus = models.AlbumStatusIgnored
			trackStatus = models.TrackStatusIgnored
		}
	}

	var albumDetail *pb.AlbumDetail
	var err error
	if skipCache {
		albumDetail, err = s.providers.GetAlbumFresh(ctx, providerName, pa.Id)
	} else {
		albumDetail, err = s.providers.GetAlbum(ctx, providerName, pa.Id)
	}
	if err != nil {
		slog.Warn("save album: fetch album detail failed", "artist_id", artistID, "album", pa.Title, "provider_id", pa.Id, "error", err)
		return
	}

	if artist != nil && !language.IsAllLanguages(artist.Languages) && albumStatus == models.AlbumStatusWatched {
		if allowed, _ := resolver.CheckAlbum(ctx, artist.Name, artist.Languages, albumDetail); !allowed {
			albumStatus = models.AlbumStatusIgnored
			trackStatus = models.TrackStatusIgnored
		}
	}

	year := intPtrOrNil(int(pa.Year))
	if year == nil && albumDetail.Year > 0 {
		y := int(albumDetail.Year)
		year = &y
	}
	cover := pa.CoverUrl
	if cover == "" {
		cover = albumDetail.CoverUrl
	}
	album := &models.Album{
		ArtistID:   artistID,
		Title:      pa.Title,
		Year:       year,
		Provider:   providerName,
		ProviderID: pa.Id,
		CoverURL:   strPtrOrNil(cover),
		RecordType: pa.RecordType,
		Status:     albumStatus,
	}
	if err := s.queries.CreateAlbum(album); err != nil {
		return
	}

	for _, pt := range albumDetail.Tracks {
		s.queries.CreateTrack(&models.Track{
			AlbumID:     album.ID,
			Title:       pt.Title,
			TrackNumber: int(pt.TrackNumber),
			DiscNumber:  int(pt.DiscNumber),
			DurationMs:  int(pt.DurationMs),
			Provider:    providerName,
			ProviderID:  pt.Id,
			Status:      trackStatus,
		})
	}
}

func (s *Server) handleWatchAlbum(w http.ResponseWriter, r *http.Request) {
	providerID := chi.URLParam(r, "id")

	var req struct {
		ArtistProviderID string   `json:"artist_provider_id"`
		ArtistName       string   `json:"artist_name"`
		ArtistImageURL   string   `json:"artist_image_url"`
		Provider         string   `json:"provider,omitempty"`
		Languages        []string `json:"languages,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	primary := req.Provider
	if primary == "" {
		primary = s.providers.Primary()
	}

	artist, err := s.queries.FindArtistByProvider(primary, req.ArtistProviderID)
	if errors.Is(err, sql.ErrNoRows) || artist == nil {
		artist = &models.Artist{
			Name:       req.ArtistName,
			Provider:   primary,
			ProviderID: req.ArtistProviderID,
			ImageURL:   strPtrOrNil(req.ArtistImageURL),
			Status:     models.ArtistStatusPartial,
			Languages:  cleanLanguages(req.Languages),
		}
		if err := s.queries.CreateArtist(artist); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to save artist")
			return
		}
	} else if req.Languages != nil {
		cleaned := cleanLanguages(req.Languages)
		_ = s.queries.UpdateArtistLanguages(artist.ID, cleaned)
		artist.Languages = cleaned
	}

	existingAlbum, _ := s.queries.FindAlbumByProvider(primary, providerID)
	if existingAlbum != nil {
		writeJSON(w, http.StatusOK, existingAlbum)
		return
	}

	albumDetail, err := s.providers.GetAlbum(r.Context(), primary, providerID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to fetch album")
		return
	}

	year := intPtrOrNil(int(albumDetail.Year))
	cover := albumDetail.CoverUrl
	album := &models.Album{
		ArtistID:   artist.ID,
		Title:      albumDetail.Title,
		Year:       year,
		Provider:   primary,
		ProviderID: albumDetail.Id,
		CoverURL:   strPtrOrNil(cover),
		RecordType: "album",
		Status:     models.AlbumStatusWatched,
	}
	if err := s.queries.CreateAlbum(album); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save album")
		return
	}

	for _, pt := range albumDetail.Tracks {
		s.queries.CreateTrack(&models.Track{
			AlbumID:     album.ID,
			Title:       pt.Title,
			TrackNumber: int(pt.TrackNumber),
			DiscNumber:  int(pt.DiscNumber),
			DurationMs:  int(pt.DurationMs),
			Provider:    primary,
			ProviderID:  pt.Id,
			Status:      models.TrackStatusWanted,
		})
	}

	s.recordActivity("album_watched", "album", album.ID,
		fmt.Sprintf("Added album to watchlist: %s - %s (%d tracks)", artist.Name, album.Title, len(albumDetail.Tracks)))

	writeJSON(w, http.StatusCreated, album)
}

func (s *Server) handleWatchTrack(w http.ResponseWriter, r *http.Request) {
	providerID := chi.URLParam(r, "id")

	var req struct {
		ArtistProviderID string `json:"artist_provider_id"`
		ArtistName       string `json:"artist_name"`
		ArtistImageURL   string `json:"artist_image_url"`
		AlbumProviderID  string `json:"album_provider_id"`
		AlbumTitle       string `json:"album_title"`
		AlbumCoverURL    string `json:"album_cover_url"`
		AlbumYear        *int   `json:"album_year"`
		Title            string `json:"title"`
		TrackNumber      int    `json:"track_number"`
		DiscNumber       int    `json:"disc_number"`
		DurationMs       int    `json:"duration_ms"`
		Provider         string `json:"provider,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	primary := req.Provider
	if primary == "" {
		primary = s.providers.Primary()
	}

	artist, err := s.queries.FindArtistByProvider(primary, req.ArtistProviderID)
	if errors.Is(err, sql.ErrNoRows) || artist == nil {
		artist = &models.Artist{
			Name:       req.ArtistName,
			Provider:   primary,
			ProviderID: req.ArtistProviderID,
			ImageURL:   strPtrOrNil(req.ArtistImageURL),
			Status:     models.ArtistStatusPartial,
		}
		if err := s.queries.CreateArtist(artist); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to save artist")
			return
		}
	}

	album, err := s.queries.FindAlbumByProvider(primary, req.AlbumProviderID)
	if errors.Is(err, sql.ErrNoRows) || album == nil {
		album = &models.Album{
			ArtistID:   artist.ID,
			Title:      req.AlbumTitle,
			Year:       req.AlbumYear,
			Provider:   primary,
			ProviderID: req.AlbumProviderID,
			CoverURL:   strPtrOrNil(req.AlbumCoverURL),
			RecordType: "album",
			Status:     models.AlbumStatusWatched,
		}
		if err := s.queries.CreateAlbum(album); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to save album")
			return
		}
	}

	track := &models.Track{
		AlbumID:     album.ID,
		Title:       req.Title,
		TrackNumber: req.TrackNumber,
		DiscNumber:  req.DiscNumber,
		DurationMs:  req.DurationMs,
		Provider:    primary,
		ProviderID:  providerID,
		Status:      models.TrackStatusWanted,
	}
	if err := s.queries.CreateTrack(track); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save track")
		return
	}

	writeJSON(w, http.StatusCreated, track)
}

// Library

func (s *Server) handleListArtists(w http.ResponseWriter, r *http.Request) {
	artists, err := s.queries.ListArtists()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list artists")
		return
	}
	if artists == nil {
		writeJSON(w, http.StatusOK, []struct{}{})
		return
	}

	healthCache := make(map[string]bool)
	for i := range artists {
		p := artists[i].Provider
		if _, ok := healthCache[p]; !ok {
			healthCache[p] = s.providers.IsHealthy(p)
		}
		artists[i].Orphaned = !healthCache[p]
	}

	writeJSON(w, http.StatusOK, artists)
}

func (s *Server) handleGetArtist(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}

	artist, err := s.queries.GetArtist(id)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "artist not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to get artist")
		return
	}

	albums, _ := s.queries.ListAlbumsByArtist(id)
	tracksByAlbum, _ := s.queries.ListTracksByArtist(id)
	for i := range albums {
		albums[i].Tracks = tracksByAlbum[albums[i].ID]
	}
	artist.Albums = albums
	artist.Orphaned = !s.providers.IsHealthy(artist.Provider)

	writeJSON(w, http.StatusOK, artist)
}

func (s *Server) handleGetAlbum(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}

	album, err := s.queries.GetAlbum(id)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "album not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to get album")
		return
	}

	tracks, _ := s.queries.ListTracksByAlbum(id)
	album.Tracks = tracks

	writeJSON(w, http.StatusOK, album)
}

// Unwatch

func (s *Server) handleToggleNewReleases(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}

	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if err := s.queries.SetArtistWatchNewReleases(id, req.Enabled); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to update artist")
		return
	}

	writeJSON(w, http.StatusOK, map[string]bool{"watch_new_releases": req.Enabled})
}

func (s *Server) handleUpdateArtistLanguages(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}

	var req struct {
		Languages []string `json:"languages"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	cleaned := cleanLanguages(req.Languages)
	if err := s.queries.UpdateArtistLanguages(id, cleaned); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to update artist languages")
		return
	}

	writeJSON(w, http.StatusOK, map[string][]string{"languages": cleaned})
}

func (s *Server) handleUnwatchArtist(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	if err := s.queries.DeleteArtist(id); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete artist")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleUnwatchAlbum(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	if err := s.queries.DeleteAlbum(id); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete album")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleIgnoreAlbum(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	if err := s.queries.UpdateAlbumStatus(id, models.AlbumStatusIgnored); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to ignore album")
		return
	}
	s.queries.UpdateTrackStatusByAlbum(id, models.TrackStatusWanted, models.TrackStatusIgnored)
	writeJSON(w, http.StatusOK, map[string]string{"status": "ignored"})
}

func (s *Server) handleUnignoreAlbum(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	if err := s.queries.UpdateAlbumStatus(id, models.AlbumStatusWatched); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to unignore album")
		return
	}
	s.queries.UpdateTrackStatusByAlbum(id, models.TrackStatusIgnored, models.TrackStatusWanted)
	writeJSON(w, http.StatusOK, map[string]string{"status": "watched"})
}

func (s *Server) handleIgnoreTrack(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	if err := s.queries.UpdateTrackStatus(id, models.TrackStatusIgnored); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to ignore track")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ignored"})
}

func (s *Server) handleUnignoreTrack(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	if err := s.queries.UpdateTrackStatus(id, models.TrackStatusWanted); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to unignore track")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "wanted"})
}

func (s *Server) handleQueueTrack(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	if err := s.queries.EnqueueDownload(id); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to queue track")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "queued"})
}

func (s *Server) handleQueueArtistTracks(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	tracks, err := s.queries.ListWantedTracksByArtist(id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list wanted tracks")
		return
	}
	artist, _ := s.queries.GetArtist(id)
	var ids []int64
	for _, t := range tracks {
		if artist != nil && !language.IsAllLanguages(artist.Languages) {
			trackLang := language.DetectTrackLanguage(t.AlbumTitle, t.Title)
			if trackLang != language.Unknown && !language.MatchesArtistLanguages(artist.Languages, trackLang) {
				continue
			}
		}
		ids = append(ids, t.ID)
	}
	queued, err := s.queries.EnqueueDownloadBatch(ids)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to queue tracks")
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"queued": queued})
}

func (s *Server) handleQueueAlbumTracks(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	tracks, err := s.queries.ListWantedTracksByAlbum(id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list wanted tracks")
		return
	}
	ids := make([]int64, len(tracks))
	for i, t := range tracks {
		ids[i] = t.ID
	}
	queued, err := s.queries.EnqueueDownloadBatch(ids)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to queue tracks")
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"queued": queued})
}

func (s *Server) handleStartManualSearch(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	var req struct {
		Query string `json:"query"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	searchID, query, err := s.downloader.StartManualSearch(r.Context(), id, req.Query)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "search failed: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"search_id": searchID, "track_id": id, "query": query})
}

func (s *Server) handlePollManualSearch(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	searchID := chi.URLParam(r, "searchId")
	if searchID == "" {
		writeError(w, http.StatusBadRequest, "missing search id")
		return
	}
	resp, err := s.downloader.PollManualSearch(r.Context(), id, searchID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "poll failed: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleDeleteManualSearch(w http.ResponseWriter, r *http.Request) {
	searchID := chi.URLParam(r, "searchId")
	if searchID == "" {
		writeError(w, http.StatusBadRequest, "missing search id")
		return
	}
	s.downloader.CleanupSearch(r.Context(), searchID)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleManualDownload(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	var req struct {
		Username string `json:"username"`
		Filename string `json:"filename"`
		Size     int64  `json:"size"`
		BitRate  int    `json:"bit_rate"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if err := s.downloader.ManualDownload(r.Context(), id, req.Username, req.Filename, req.Size, req.BitRate); err != nil {
		writeError(w, http.StatusInternalServerError, "download failed: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "downloading"})
}

func (s *Server) handleUnwatchTrack(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}

	if r.URL.Query().Get("delete") == "true" {
		track, err := s.queries.GetTrackWithMeta(id)
		if err == nil && track.Status == models.TrackStatusOwned {
			if track.FilePath != nil {
				library.DeleteFile(s.libraryDir, *track.FilePath)
			}
			s.triggerScanAsync()
		}
	}

	if err := s.queries.DeleteTrack(id); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete track")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Downloads

func (s *Server) handleDownloadProgress(w http.ResponseWriter, r *http.Request) {
	progress, err := s.downloader.GetProgress(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to get progress")
		return
	}
	writeJSON(w, http.StatusOK, progress)
}

func (s *Server) handleListDownloads(w http.ResponseWriter, r *http.Request) {
	status := r.URL.Query().Get("status")
	downloads, err := s.queries.ListDownloadsWithTrack(status)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list downloads")
		return
	}
	if downloads == nil {
		downloads = []models.DownloadQueueItem{}
	}
	writeJSON(w, http.StatusOK, downloads)
}

func (s *Server) handleQueueDownloads(w http.ResponseWriter, r *http.Request) {
	tracks, err := s.queries.ListWantedTracks()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list wanted tracks")
		return
	}
	var ids []int64
	for _, t := range tracks {
		if !language.IsAllLanguages(t.ArtistLanguages) {
			trackLang := language.DetectTrackLanguage(t.AlbumTitle, t.Title)
			if trackLang != language.Unknown && !language.MatchesArtistLanguages(t.ArtistLanguages, trackLang) {
				continue
			}
		}
		ids = append(ids, t.ID)
	}
	queued, err := s.queries.EnqueueDownloadBatch(ids)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to queue tracks")
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"queued": queued})
}

func (s *Server) handleDeleteDownload(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	dl, err := s.queries.GetDownload(id)
	if err != nil {
		writeError(w, http.StatusNotFound, "download not found")
		return
	}
	s.downloader.CancelTransfer(r.Context(), dl)
	if err := s.queries.DeleteDownload(id); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete download")
		return
	}
	if dl.Status == models.DownloadStatusDownloading || dl.Status == models.DownloadStatusSearching || dl.Status == models.DownloadStatusPending {
		_ = s.queries.UpdateTrackStatus(dl.TrackID, models.TrackStatusWanted)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleClearDownloadsByStatus(w http.ResponseWriter, r *http.Request) {
	status := r.URL.Query().Get("status")
	if status == "" {
		writeError(w, http.StatusBadRequest, "status parameter required")
		return
	}
	allowed := map[string]bool{"failed": true, "complete": true, "pending": true, "downloading": true, "searching": true, "paused": true}
	if !allowed[status] {
		writeError(w, http.StatusBadRequest, "can only clear failed, complete, pending, downloading, searching, or paused downloads")
		return
	}
	resetTrack := status == "downloading" || status == "searching" || status == "pending" || status == "paused"
	if resetTrack {
		s.queries.ResetTrackStatusForDownloads(status)
	}
	deleted, err := s.queries.DeleteDownloadsByStatus(status)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to clear downloads")
		return
	}
	writeJSON(w, http.StatusOK, map[string]int64{"deleted": deleted})
}

func (s *Server) handlePauseDownload(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}

	d, err := s.queries.GetDownload(id)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "download not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to get download")
		return
	}

	if d.Status == models.DownloadStatusDownloading || d.Status == models.DownloadStatusSearching {
		s.downloader.CancelTransfer(r.Context(), d)
	}

	if err := s.queries.PauseDownload(id); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to pause download")
		return
	}

	s.recordActivity("download_paused", "track", d.TrackID, fmt.Sprintf("Paused download #%d", id))
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "paused",
		"id":     id,
	})
}

func (s *Server) handleResumeDownload(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}

	d, err := s.queries.GetDownload(id)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "download not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to get download")
		return
	}

	if err := s.queries.ResumeDownload(id); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to resume download")
		return
	}

	s.recordActivity("download_resumed", "track", d.TrackID, fmt.Sprintf("Resumed download #%d", id))
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "pending",
		"id":     id,
	})
}

func (s *Server) handlePauseAllDownloads(w http.ResponseWriter, r *http.Request) {
	if err := s.queries.SetSetting("downloads_paused", "true"); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to set pause state")
		return
	}

	s.downloader.CancelAllActive(r.Context())
	affected, err := s.queries.PauseAllDownloads()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to pause downloads")
		return
	}

	s.recordActivity("all_downloads_paused", "queue", 0, fmt.Sprintf("Paused all downloads (%d items paused)", affected))
	writeJSON(w, http.StatusOK, map[string]any{
		"status":   "paused",
		"affected": affected,
	})
}

func (s *Server) handleResumeAllDownloads(w http.ResponseWriter, r *http.Request) {
	if err := s.queries.SetSetting("downloads_paused", "false"); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to set resume state")
		return
	}

	affected, err := s.queries.ResumeAllDownloads()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to resume downloads")
		return
	}

	s.recordActivity("all_downloads_resumed", "queue", 0, fmt.Sprintf("Resumed all downloads (%d items resumed)", affected))
	writeJSON(w, http.StatusOK, map[string]any{
		"status":   "resumed",
		"affected": affected,
	})
}

func (s *Server) handleRetryDownload(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	if err := s.queries.ResetDownloadForRetry(id); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to retry download")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "pending"})
}

// Providers

func (s *Server) handleListProviders(w http.ResponseWriter, r *http.Request) {
	providers := s.providers.ListProviders()
	writeJSON(w, http.StatusOK, providers)
}

func (s *Server) handleListActivity(w http.ResponseWriter, r *http.Request) {
	limit := 50
	if l := r.URL.Query().Get("limit"); l != "" {
		fmt.Sscanf(l, "%d", &limit)
	}
	var offset int
	if o := r.URL.Query().Get("offset"); o != "" {
		fmt.Sscanf(o, "%d", &offset)
	}
	items, err := s.activityLog.List(limit, offset)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list activity")
		return
	}
	if items == nil {
		items = []models.ActivityLog{}
	}
	total, _ := s.activityLog.Count()
	writeJSON(w, http.StatusOK, map[string]any{
		"items": items,
		"total": total,
	})
}

func (s *Server) handleClearCache(w http.ResponseWriter, r *http.Request) {
	s.cache.Clear()
	writeJSON(w, http.StatusOK, map[string]string{"status": "cleared"})
}

func (s *Server) handleRelinkEntity(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}

	var req struct {
		Provider   string `json:"provider"`
		ProviderID string `json:"provider_id"`
		Sync       bool   `json:"sync"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if strings.TrimSpace(req.ProviderID) == "" {
		writeError(w, http.StatusBadRequest, "provider_id is required")
		return
	}

	targetProvider := strings.TrimSpace(req.Provider)
	if targetProvider == "" {
		targetProvider = s.providers.Primary()
	}
	if targetProvider == provider.LocalProvider || !s.providers.HasProvider(targetProvider) {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid or unregistered provider %q", targetProvider))
		return
	}

	path := r.URL.Path
	var err2 error
	reconciling := false
	switch {
	case strings.Contains(path, "/relink/artist/"):
		// Capture the pre-relink provider: only promoting a local import runs the
		// discography reconcile. A real->real swap stays a plain re-stamp unless sync=true.
		prev, _ := s.queries.GetArtist(id)
		if err2 = s.queries.RelinkArtist(id, targetProvider, req.ProviderID); err2 == nil {
			if prev != nil && prev.Provider == provider.LocalProvider {
				_ = s.queries.UpdateArtistStatus(id, models.ArtistStatusWatched)
				reconciling = true
				providerID := req.ProviderID
				s.startTask(
					fmt.Sprintf("reconcile-artist-%d", id),
					"reconcile_artist",
					fmt.Sprintf("Linking library: %s", prev.Name),
					"Fetching provider discography...",
					0,
					id,
				)
				s.bgWork.Add(1)
				go func() {
					defer s.bgWork.Done()
					s.reconcileLocalArtist(targetProvider, id, providerID)
				}()
			} else if req.Sync {
				if updated, err := s.queries.GetArtist(id); err == nil && updated != nil {
					reconciling = s.syncArtistAsync(updated, true)
				}
			}
		}
	case strings.Contains(path, "/relink/album/"):
		if err2 = s.queries.RelinkAlbum(id, targetProvider, req.ProviderID); err2 == nil &&
			s.albumHasLocalTracks(id) {
			reconciling = true
			albumID, providerID := id, req.ProviderID
			s.bgWork.Add(1)
			go func() {
				defer s.bgWork.Done()
				s.reconcileAlbumTracks(context.Background(), targetProvider, albumID, providerID)
			}()
		}
	case strings.Contains(path, "/relink/track/"):
		// A track is a leaf — nothing to reconcile beneath it.
		err2 = s.queries.RelinkTrack(id, targetProvider, req.ProviderID)
	default:
		writeError(w, http.StatusBadRequest, "invalid relink target")
		return
	}

	if err2 != nil {
		writeError(w, http.StatusInternalServerError, "failed to relink")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"status": "relinked", "reconciling": reconciling})
}

// Settings

var sensitiveSettings = map[string]bool{
	"navidrome_password":    true,
	"music_assistant_token": true,
	"arcod_password":        true,
	"arcod_token":           true,
	"spotify_client_secret": true,
	"lang_llm_api_key":      true,
}

var hiddenSettings = map[string]bool{
	"slskd_url":                  true,
	"slskd_api_key":              true,
	"library_path":               true,
	"scan_interval":              true,
	"download_format_preference": true,
	"min_bitrate":                true,
	"arcod_accounts":             true,
}

const redactedPlaceholder = "••••••••"

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	settings, err := s.queries.AllSettings()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to get settings")
		return
	}
	for k := range settings {
		if hiddenSettings[k] {
			delete(settings, k)
		} else if sensitiveSettings[k] {
			settings[k] = redactedPlaceholder
		}
	}
	writeJSON(w, http.StatusOK, settings)
}

func (s *Server) handleUpdateSettings(w http.ResponseWriter, r *http.Request) {
	var settings map[string]string
	if err := json.NewDecoder(r.Body).Decode(&settings); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	// Validate everything before saving anything, so a bad value can't leave
	// the settings half-applied.
	if v, ok := settings[naming.SettingKey]; ok && strings.TrimSpace(v) != "" {
		if err := naming.Validate(v); err != nil {
			writeError(w, http.StatusBadRequest, "invalid naming template: "+err.Error())
			return
		}
	}
	if v, ok := settings["download_source_priority"]; ok && strings.TrimSpace(v) != "" {
		norm, err := downloader.ValidateSourcePriority(v)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid download_source_priority: "+err.Error())
			return
		}
		if b, err := json.Marshal(norm); err == nil {
			settings["download_source_priority"] = string(b)
		}
	}
	for _, boolKey := range []string{"arcod_enabled", "slskd_enabled", "lang_allow_unknown", "lang_llm_enabled"} {
		if v, ok := settings[boolKey]; ok && v != "" && v != "true" && v != "false" {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid %s: must be 'true' or 'false'", boolKey))
			return
		}
	}
	if v, ok := settings["lang_llm_url"]; ok && strings.TrimSpace(v) != "" {
		lower := strings.ToLower(strings.TrimSpace(v))
		if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
			writeError(w, http.StatusBadRequest, "invalid lang_llm_url: must start with http:// or https://")
			return
		}
	}
	if v, ok := settings["max_concurrent_downloads"]; ok && strings.TrimSpace(v) != "" {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || n < 1 || n > 20 {
			writeError(w, http.StatusBadRequest, "invalid max_concurrent_downloads: must be a number between 1 and 20")
			return
		}
	}
	for k, v := range settings {
		if hiddenSettings[k] {
			continue
		}
		if sensitiveSettings[k] && v == redactedPlaceholder {
			continue
		}
		if err := s.queries.SetSetting(k, v); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to save settings")
			return
		}
	}
	writeJSON(w, http.StatusOK, settings)
}

// namingPreviewMeta is the sample metadata rendered by the settings UI's
// live template preview.
var namingPreviewMeta = naming.Meta{
	Artist: "Radiohead",
	Album:  "OK Computer",
	Year:   1997,
	Track:  6,
	Disc:   1,
	Title:  "Karma Police",
}

func (s *Server) handleNamingPreview(w http.ResponseWriter, r *http.Request) {
	tmpl := r.URL.Query().Get("template")
	if strings.TrimSpace(tmpl) == "" {
		tmpl = naming.DefaultTemplate
	}
	path, err := naming.Render(tmpl, namingPreviewMeta)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"path": path + ".flac"})
}

// Arcod Account Pool Handlers

func (s *Server) arcodClient() *arcod.Client {
	if s.downloader != nil {
		if c, ok := s.downloader.Arcod().(*arcod.Client); ok && c != nil {
			return c
		}
	}
	if s.arcodInstance == nil {
		s.arcodInstance = arcod.NewClient(s.queries, "")
	}
	return s.arcodInstance
}

func (s *Server) handleListArcodAccounts(w http.ResponseWriter, r *http.Request) {
	accounts := s.arcodClient().ListAccounts(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"accounts": accounts,
	})
}

func (s *Server) handleAddArcodAccount(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Email    string `json:"email"`
		Password string `json:"password"`
		Token    string `json:"token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	acc, err := s.arcodClient().AddAccount(r.Context(), req.Email, req.Password, req.Token)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, acc)
}

func (s *Server) handleAutoCreateArcodAccount(w http.ResponseWriter, r *http.Request) {
	acc, err := s.arcodClient().AutoCreateAccount(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, acc)
}

func (s *Server) handleUpdateArcodAccount(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "id is required")
		return
	}
	var req struct {
		Email    string `json:"email"`
		Password string `json:"password"`
		Token    string `json:"token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	acc, err := s.arcodClient().UpdateAccount(r.Context(), id, req.Email, req.Password, req.Token)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, acc)
}

func (s *Server) handleDeleteArcodAccount(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "id is required")
		return
	}
	if err := s.arcodClient().DeleteAccount(id); err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "deleted"})
}

func (s *Server) handleTestArcodAccount(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "id is required")
		return
	}
	if err := s.arcodClient().TestAccount(r.Context(), id); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"message": err.Error(),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"message": "Account login verified successfully",
	})
}

// Library import

func (s *Server) handleStartImport(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path   string `json:"path"`
		DryRun bool   `json:"dry_run"`
	}
	if r.ContentLength > 0 {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid request body")
			return
		}
	}
	if err := s.importer.Start(req.Path, req.DryRun); err != nil {
		status := http.StatusBadRequest
		if strings.Contains(err.Error(), "already running") {
			status = http.StatusConflict
		}
		writeError(w, status, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, s.importer.Status())
}

func (s *Server) handleImportStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.importer.Status())
}

// Blacklist & Cooldowns

func (s *Server) handleListBlacklist(w http.ResponseWriter, r *http.Request) {
	entries, err := s.queries.ListBlacklist()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list blacklist")
		return
	}
	writeJSON(w, http.StatusOK, entries)
}

func (s *Server) handleDeleteBlacklistEntry(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	if err := s.queries.DeleteBlacklistEntry(id); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete blacklist entry")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleClearBlacklist(w http.ResponseWriter, r *http.Request) {
	if err := s.queries.ClearBlacklist(); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to clear blacklist")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleListCooldowns(w http.ResponseWriter, r *http.Request) {
	cooldowns, err := s.queries.ListActiveCooldowns()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list cooldowns")
		return
	}
	writeJSON(w, http.StatusOK, cooldowns)
}

func (s *Server) handleDeleteCooldown(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}
	if err := s.queries.DeleteCooldown(id); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete cooldown")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleClearCooldowns(w http.ResponseWriter, r *http.Request) {
	if err := s.queries.ClearCooldowns(); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to clear cooldowns")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Reject

func (s *Server) handleRejectTrack(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}

	switch err := s.reject.Reject(id); {
	case errors.Is(err, reject.ErrNotFound):
		writeError(w, http.StatusNotFound, "track not found")
		return
	case errors.Is(err, reject.ErrNotOwned):
		writeError(w, http.StatusBadRequest, "track is not owned")
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, "failed to reject track")
		return
	}

	s.triggerScanAsync()

	writeJSON(w, http.StatusOK, map[string]string{"status": "rejected"})
}

func (s *Server) handleRejectTrackByName(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Artist string `json:"artist"`
		Title  string `json:"title"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Artist == "" || req.Title == "" {
		writeError(w, http.StatusBadRequest, "artist and title are required")
		return
	}

	track, err := s.queries.FindOwnedTrackByName(req.Artist, req.Title)
	if err != nil {
		writeError(w, http.StatusNotFound, "no owned track found matching artist/title")
		return
	}

	if err := s.reject.RejectTrack(track); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to reject track")
		return
	}

	s.triggerScanAsync()

	writeJSON(w, http.StatusOK, map[string]string{"status": "rejected"})
}

// Helpers

// triggerScanAsync fans out a library rescan to all post-download notifiers
// (Navidrome, Music Assistant) in the background.
func (s *Server) triggerScanAsync() {
	s.bgWork.Add(1)
	go func() {
		defer s.bgWork.Done()
		for _, n := range s.downloader.Notifiers() {
			n.TriggerScan(context.Background())
		}
	}()
}

func strPtrOrNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func intPtrOrNil(v int) *int {
	if v == 0 {
		return nil
	}
	return &v
}
