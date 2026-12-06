# ADR-0008: Match Arcod Releases by Catalogue Identifiers (UPC / ISRC) Before Titles

## Status

Accepted (2026-12-06) — implemented in `internal/services/arcod/catalog.go` (matching ladder), `internal/services/downloader/catalog.go` (lazy resolution), migration `016_catalog_ids.sql`, and ISRC capture in the MusicBrainz / Deezer / Spotify providers.

## Context

Arcod (a Qobuz-catalogue proxy) is the primary download source. Matching a wanted track to an Arcod track was purely textual: artist + title (+ album, duration, position) through `internal/matching`.

Text matching fails across scripts. Metadata providers (Spotify especially) often return English or romanized names — "Kenshi Yonezu", "Uma to Shika" — while the Qobuz catalogue lists the native script — "米津玄師", "馬と鹿". The previous fix (a "Pass 2" album-position + duration fallback inside `pickBestMatch`) still required the **artist and album titles** to match textually, and the **search query itself** was built from the romanized names, so the native-script tracks were frequently not even in the result set. Japanese, Korean, Chinese and many Indic releases were affected.

Verified against the live Arcod API (2026-12):

- Every search track result carries `isrc`; every album carries `upc`.
- Searching an ISRC (`/api/get-music?q=JPP302300335`) returns exactly the tracks with that ISRC.
- Searching a UPC returns the album (in `data.albums`), and `/api/get-album?album_id=…` returns its full tracklist with `isrc`, `track_number`, `media_number`, `duration`.

Providers already expose these: Spotify and Deezer albums carry a UPC (Spotify's was already passed through in album metadata), MusicBrainz releases a barcode; per-track ISRCs come from Deezer album tracks, MusicBrainz recordings (`inc=isrcs`), and Spotify's full-track endpoint.

## Decision

**Match on language-independent catalogue identifiers first; fall back to the existing text matcher only when neither resolves.**

`arcod.FindBestTrackMatch` runs a ladder:

1. **UPC → exact release.** Resolve the album barcode to an Arcod album id (search by UPC, compare normalized barcodes — 12-digit UPC-A and 13-digit EAN compare equal), fetch the tracklist (cached 30 min), then pick by **ISRC equality**, else by **disc + track position confirmed by duration** (±5 s or 3 %). Titles and artist names are ignored on this path — it *is* the cross-script path. One search + one album fetch serves every track of the album.
2. **ISRC search.** If the release isn't in the catalogue (regional UPC differences), search the ISRC and choose among hits — same recording — preferring the requested release (UPC, then album title), duration agreement, then FLAC resolution.
3. **Text matching** (unchanged `findByMetadata`, including its album-position fallback) for tracks with no identifiers.

Rate-limit errors propagate from steps 1–2 (the downloader defers and retries as before); other identifier-lookup errors are logged and fall through to step 3, so identifiers can only add matches, never block one.

**Storage is additive and lazy.** Migration 016 adds nullable `albums.upc` and `tracks.isrc`. No creation path was changed: the downloader resolves missing identifiers on first use by fetching the album from the entity's provider (`provider.Manager.GetAlbum`, which is cache-backed), persists the UPC and every track ISRC of that album, and throttles repeat lookups per album (6 h). Existing libraries are therefore backfilled one album at a time, only as their tracks are downloaded. Relinking an album/track to another provider clears its identifiers (they belong to the old provider's release).

Manual search surfaces the identifier match at the top of the Arcod results even when the text query missed it.

## Alternatives considered

- **Transliteration / romanization tables** (kana→romaji, hangul→RR, Indic→ISO 15919). Many-to-many and lossy (official English titles aren't transliterations at all — "Lemon" vs "レモン"), language-specific, and still fuzzy. Rejected as primary; identifiers are exact.
- **Localized provider metadata** (Spotify `Accept-Language: ja`). Returns native names for some artists, but is provider-specific, inconsistent per artist, and doubles provider traffic. Not needed once identifiers resolve.
- **Loosen the text fallback** (drop the artist/album text requirement when scripts differ). Raises false-positive risk (same position + similar duration on an unrelated album) without fixing the search-query problem.
- **Eager backfill migration** fetching identifiers for every existing album at startup. Hammers providers (MusicBrainz is 1 req/s) and delays boot; lazy resolution reaches the same state for every album that actually needs downloading.

## Consequences

- Cross-script releases match whenever the provider supplies a UPC or ISRC — exact, not fuzzy.
- First track of an album costs one provider album fetch (usually a cache hit) plus one Arcod search + one album fetch; later tracks of the same album cost nothing.
- Spotify ISRC capture is best-effort: if the batch track endpoint is unavailable to the app, UPC (from the album object) still drives step 1.
- Upgrading needs no data migration and changes no existing row; rolling back to a build without migration 016 leaves the extra nullable columns harmlessly unused.
