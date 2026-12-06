package db

import (
	"database/sql"
	"strings"
)

// TrackCatalogIDs carries the identifiers needed to resolve a track's ISRC and
// its album's UPC (ADR-0008).
type TrackCatalogIDs struct {
	TrackID         int64
	TrackProviderID string
	ISRC            string
	AlbumID         int64
	AlbumProvider   string
	AlbumProviderID string
	UPC             string
	AlbumHasAnyISRC bool
}

func (q *Queries) GetTrackCatalogIDs(trackID int64) (*TrackCatalogIDs, error) {
	var (
		c         TrackCatalogIDs
		isrc, upc sql.NullString
		anyISRC   int
	)
	err := q.db.QueryRow(
		`SELECT t.id, t.provider_id, t.isrc, al.id, al.provider, al.provider_id, al.upc,
		        EXISTS (SELECT 1 FROM tracks t2 WHERE t2.album_id = al.id AND t2.isrc IS NOT NULL AND t2.isrc <> '')
		 FROM tracks t JOIN albums al ON al.id = t.album_id
		 WHERE t.id = ?`, trackID,
	).Scan(&c.TrackID, &c.TrackProviderID, &isrc, &c.AlbumID, &c.AlbumProvider, &c.AlbumProviderID, &upc, &anyISRC)
	if err != nil {
		return nil, err
	}
	c.ISRC = strings.TrimSpace(isrc.String)
	c.UPC = strings.TrimSpace(upc.String)
	c.AlbumHasAnyISRC = anyISRC == 1
	return &c, nil
}

// SetAlbumUPC records an album's barcode when it isn't already set.
func (q *Queries) SetAlbumUPC(albumID int64, upc string) error {
	_, err := q.db.Exec(`UPDATE albums SET upc = ? WHERE id = ? AND (upc IS NULL OR upc = '')`, upc, albumID)
	return err
}

// SetAlbumTrackISRCs records ISRCs for an album's tracks keyed by the tracks'
// provider ids; existing values are kept.
func (q *Queries) SetAlbumTrackISRCs(albumID int64, isrcByProviderID map[string]string) error {
	if len(isrcByProviderID) == 0 {
		return nil
	}
	tx, err := q.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(`UPDATE tracks SET isrc = ? WHERE album_id = ? AND provider_id = ? AND (isrc IS NULL OR isrc = '')`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for pid, isrc := range isrcByProviderID {
		if _, err := stmt.Exec(isrc, albumID, pid); err != nil {
			return err
		}
	}
	return tx.Commit()
}
