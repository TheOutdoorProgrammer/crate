package db

import (
	"github.com/TheOutdoorProgrammer/crate/internal/models"
)

// ListTracksByArtist returns every track of an artist grouped by album id, in
// one query. Replaces the N+1 ListTracksByAlbum loop on the artist page.
// Ordering within each album matches ListTracksByAlbum.
func (q *Queries) ListTracksByArtist(artistID int64) (map[int64][]models.Track, error) {
	rows, err := q.db.Query(
		`SELECT t.id, t.album_id, t.title, t.track_number, t.disc_number, t.duration_ms, t.provider, t.provider_id,
		        t.status, t.file_path, t.downloaded_from, t.downloaded_filename, t.download_format, t.download_bitrate, t.created_at, t.updated_at
		 FROM tracks t
		 JOIN albums al ON al.id = t.album_id
		 WHERE al.artist_id = ?
		 ORDER BY t.album_id, t.disc_number, t.track_number`, artistID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[int64][]models.Track)
	for rows.Next() {
		var t models.Track
		if err := rows.Scan(&t.ID, &t.AlbumID, &t.Title, &t.TrackNumber, &t.DiscNumber, &t.DurationMs,
			&t.Provider, &t.ProviderID, &t.Status, &t.FilePath, &t.DownloadedFrom, &t.DownloadedFilename,
			&t.DownloadFormat, &t.DownloadBitrate, &t.CreatedAt, &t.UpdatedAt); err != nil {
			return nil, err
		}
		out[t.AlbumID] = append(out[t.AlbumID], t)
	}
	return out, rows.Err()
}

// StatusSummary holds the aggregate counts behind GET /api/status, computed
// with a few COUNT queries instead of loading every row.
type StatusSummary struct {
	ArtistsCount      int
	ArtistsByProvider map[string]int
	TotalTracks       int
	OwnedTracks       int
	WantedTracks      int
	DownloadsByStatus map[string]int
}

func (q *Queries) GetStatusSummary() (*StatusSummary, error) {
	s := &StatusSummary{
		ArtistsByProvider: make(map[string]int),
		DownloadsByStatus: make(map[string]int),
	}

	rows, err := q.db.Query(`SELECT provider, COUNT(*) FROM artists GROUP BY provider`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var p string
		var n int
		if err := rows.Scan(&p, &n); err != nil {
			rows.Close()
			return nil, err
		}
		s.ArtistsByProvider[p] = n
		s.ArtistsCount += n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if err := q.db.QueryRow(
		`SELECT COUNT(*),
		        COALESCE(SUM(CASE WHEN status = 'owned' THEN 1 ELSE 0 END), 0),
		        COALESCE(SUM(CASE WHEN status = 'wanted' THEN 1 ELSE 0 END), 0)
		 FROM tracks`,
	).Scan(&s.TotalTracks, &s.OwnedTracks, &s.WantedTracks); err != nil {
		return nil, err
	}

	rows, err = q.db.Query(`SELECT status, COUNT(*) FROM download_queue GROUP BY status`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var st string
		var n int
		if err := rows.Scan(&st, &n); err != nil {
			return nil, err
		}
		s.DownloadsByStatus[st] = n
	}
	return s, rows.Err()
}
