package downloader

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TheOutdoorProgrammer/crate/internal/db"
	"github.com/TheOutdoorProgrammer/crate/internal/models"
	"github.com/TheOutdoorProgrammer/crate/internal/services/arcod"
	"github.com/TheOutdoorProgrammer/crate/internal/services/slskd"
)

func TestRetryDelay(t *testing.T) {
	for i := 0; i < 4; i++ {
		got := retryDelay(i)
		if got != 1*time.Hour {
			t.Errorf("retryDelay(%d) = %v, want 1h", i, got)
		}
	}
	if got := retryDelay(10); got != 1*time.Hour {
		t.Errorf("retryDelay(10) = %v, want 1h", got)
	}
}

func TestRetryDelayTotal(t *testing.T) {
	var total time.Duration
	for i := 0; i < 4; i++ {
		total += retryDelay(i)
	}
	if total != 4*time.Hour {
		t.Errorf("total retry time %v, want 4h", total)
	}
}

type fakeAvailability struct {
	blocked    map[string]bool
	cooledDown map[string]bool
}

func (f *fakeAvailability) IsBlacklisted(username, filename string) bool {
	return f.blocked[username+"|"+filename]
}

func (f *fakeAvailability) IsUserCooledDown(username string) bool {
	if f.cooledDown == nil {
		return false
	}
	return f.cooledDown[username]
}

var defaultCfg = scoringConfig{fallbackEnabled: true}

func TestPickBestFilePrefersFLAC(t *testing.T) {
	results := []slskd.SearchResult{
		{
			Username:          "user1",
			HasFreeUploadSlot: true,
			Files: []slskd.SearchFile{
				{Filename: "music/Artist - Track.mp3", Size: 8000000, BitRate: 320},
				{Filename: "music/Artist - Track.flac", Size: 30000000},
			},
		},
	}
	track := &models.Track{Title: "Track", ArtistName: "Artist"}
	best := pickBestFile(results, track, nil, defaultCfg)
	if best == nil {
		t.Fatal("expected a result")
	}
	if best.file.Filename != "music/Artist - Track.flac" {
		t.Errorf("expected FLAC, got %s", best.file.Filename)
	}
}

func TestPickBestFileSkipsLocked(t *testing.T) {
	results := []slskd.SearchResult{
		{
			Username: "user1",
			Files: []slskd.SearchFile{
				{Filename: "music/Artist - Track.flac", Size: 30000000, IsLocked: true},
				{Filename: "music/Artist - Track.mp3", Size: 8000000, BitRate: 256},
			},
		},
	}
	track := &models.Track{Title: "Track", ArtistName: "Artist"}
	best := pickBestFile(results, track, nil, defaultCfg)
	if best == nil {
		t.Fatal("expected a result")
	}
	if best.file.Filename != "music/Artist - Track.mp3" {
		t.Errorf("expected mp3 (flac locked), got %s", best.file.Filename)
	}
}

func TestPickBestFileSkipsBlacklisted(t *testing.T) {
	results := []slskd.SearchResult{
		{
			Username:          "baduser",
			HasFreeUploadSlot: true,
			Files: []slskd.SearchFile{
				{Filename: "music/Artist - Track.flac", Size: 30000000},
			},
		},
		{
			Username:          "gooduser",
			HasFreeUploadSlot: true,
			Files: []slskd.SearchFile{
				{Filename: "music/Artist - Track.mp3", Size: 8000000, BitRate: 320},
			},
		},
	}

	bl := &fakeAvailability{blocked: map[string]bool{
		"baduser|music/Artist - Track.flac": true,
	}}

	track := &models.Track{Title: "Track", ArtistName: "Artist"}
	best := pickBestFile(results, track, bl, defaultCfg)
	if best == nil {
		t.Fatal("expected a result")
	}
	if best.username != "gooduser" {
		t.Errorf("expected gooduser (baduser blacklisted), got %s", best.username)
	}
}

func TestQualityTierRank(t *testing.T) {
	tiers := []models.QualityTier{
		{Format: "flac", Label: "FLAC"},
		{Format: "mp3", MinBitrate: 320, Label: "MP3 320kbps"},
		{Format: "mp3", MinBitrate: 256, Label: "MP3 256kbps"},
	}

	tests := []struct {
		format  string
		bitrate int
		want    int
	}{
		{"flac", 0, 0},
		{"FLAC", 0, 0},
		{"mp3", 320, 1},
		{"mp3", 256, 2},
		{"mp3", 128, -1},
		{"ogg", 0, -1},
	}

	for _, tt := range tests {
		got := QualityTierRank(tiers, tt.format, tt.bitrate)
		if got != tt.want {
			t.Errorf("QualityTierRank(%q, %d) = %d, want %d", tt.format, tt.bitrate, got, tt.want)
		}
	}
}

func TestIsUpgradeable(t *testing.T) {
	tiers := []models.QualityTier{
		{Format: "flac", Label: "FLAC"},
		{Format: "mp3", MinBitrate: 320, Label: "MP3 320kbps"},
	}

	mp3 := "mp3"
	flac := "flac"
	br320 := 320

	tests := []struct {
		name  string
		track *models.Track
		want  bool
	}{
		{"mp3 is upgradeable to flac", &models.Track{DownloadFormat: &mp3, DownloadBitrate: &br320}, true},
		{"flac is not upgradeable", &models.Track{DownloadFormat: &flac}, false},
		{"no format is upgradeable", &models.Track{}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := IsUpgradeable(tiers, tt.track)
			if got != tt.want {
				t.Errorf("IsUpgradeable() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPickBestFileReturnsNilWhenAllBlacklisted(t *testing.T) {
	results := []slskd.SearchResult{
		{
			Username: "user1",
			Files: []slskd.SearchFile{
				{Filename: "music/Artist - Track.flac", Size: 30000000},
			},
		},
	}

	bl := &fakeAvailability{blocked: map[string]bool{
		"user1|music/Artist - Track.flac": true,
	}}

	track := &models.Track{Title: "Track", ArtistName: "Artist"}
	best := pickBestFile(results, track, bl, defaultCfg)
	if best != nil {
		t.Errorf("expected nil when all results blacklisted, got %s", best.file.Filename)
	}
}

func TestScoreCandidatesReturnsSortedResults(t *testing.T) {
	results := []slskd.SearchResult{
		{
			Username:          "user1",
			HasFreeUploadSlot: true,
			Files: []slskd.SearchFile{
				{Filename: "music/Artist - Track.mp3", Size: 8000000, BitRate: 256},
				{Filename: "music/Artist - Track.flac", Size: 30000000},
			},
		},
		{
			Username: "user2",
			Files: []slskd.SearchFile{
				{Filename: "music/Artist - Track.mp3", Size: 7000000, BitRate: 320},
			},
		},
	}

	track := &models.Track{Title: "Track", ArtistName: "Artist"}
	scored := scoreCandidates(results, track, nil, defaultCfg)

	if len(scored) != 3 {
		t.Fatalf("expected 3 results, got %d", len(scored))
	}
	if filepath.Ext(scored[0].file.Filename) != ".flac" {
		t.Errorf("expected FLAC first, got %s", filepath.Ext(scored[0].file.Filename))
	}
	for i := 1; i < len(scored); i++ {
		if scored[i].score > scored[i-1].score {
			t.Errorf("results not sorted: index %d score %d > index %d score %d",
				i, scored[i].score, i-1, scored[i-1].score)
		}
	}
}

func TestScoreCandidatesExcludesBlacklisted(t *testing.T) {
	results := []slskd.SearchResult{
		{
			Username: "user1",
			Files: []slskd.SearchFile{
				{Filename: "music/Artist - Track.flac", Size: 30000000},
			},
		},
	}

	bl := &fakeAvailability{blocked: map[string]bool{
		"user1|music/Artist - Track.flac": true,
	}}

	track := &models.Track{Title: "Track", ArtistName: "Artist"}
	scored := scoreCandidates(results, track, bl, defaultCfg)

	if len(scored) != 0 {
		t.Errorf("expected 0 results when blacklisted, got %d", len(scored))
	}
}

func TestQualityTierRankEmptyTiers(t *testing.T) {
	rank := QualityTierRank(nil, "flac", 0)
	if rank != -1 {
		t.Errorf("expected -1 for empty tiers, got %d", rank)
	}
}

func TestIsUpgradeableEmptyTiers(t *testing.T) {
	mp3 := "mp3"
	track := &models.Track{DownloadFormat: &mp3}
	if IsUpgradeable(nil, track) {
		t.Error("expected not upgradeable with empty tiers")
	}
}

func TestQualityTierRankMatchesBitrateThreshold(t *testing.T) {
	tiers := []models.QualityTier{
		{Format: "mp3", MinBitrate: 320, Label: "MP3 320"},
		{Format: "mp3", MinBitrate: 192, Label: "MP3 192"},
	}

	if r := QualityTierRank(tiers, "mp3", 320); r != 0 {
		t.Errorf("320kbps should match tier 0, got %d", r)
	}
	if r := QualityTierRank(tiers, "mp3", 256); r != 1 {
		t.Errorf("256kbps should match tier 1 (192+), got %d", r)
	}
	if r := QualityTierRank(tiers, "mp3", 128); r != -1 {
		t.Errorf("128kbps should not match any tier, got %d", r)
	}
}

func TestTierBasedScoreWithTiers(t *testing.T) {
	cfg := scoringConfig{
		tiers: []models.QualityTier{
			{Format: "flac", Label: "FLAC"},
			{Format: "mp3", MinBitrate: 320, Label: "MP3 320"},
			{Format: "mp3", MinBitrate: 256, Label: "MP3 256"},
		},
		fallbackEnabled: true,
	}

	tests := []struct {
		ext       string
		bitRate   int
		wantScore int
		wantOK    bool
	}{
		{".flac", 0, 100, true},
		{".mp3", 320, 75, true},
		{".mp3", 256, 50, true},
		{".ogg", 256, 15, true},
	}

	for _, tt := range tests {
		score, ok := tierBasedScore(tt.ext, tt.bitRate, cfg)
		if ok != tt.wantOK {
			t.Errorf("tierBasedScore(%q, %d): ok=%v, want %v", tt.ext, tt.bitRate, ok, tt.wantOK)
		}
		if score != tt.wantScore {
			t.Errorf("tierBasedScore(%q, %d) = %d, want %d", tt.ext, tt.bitRate, score, tt.wantScore)
		}
	}
}

func TestTierBasedScoreRejectsWhenFallbackDisabled(t *testing.T) {
	cfg := scoringConfig{
		tiers: []models.QualityTier{
			{Format: "flac", Label: "FLAC"},
		},
		fallbackEnabled: false,
	}

	score, ok := tierBasedScore(".mp3", 320, cfg)
	if ok {
		t.Errorf("expected rejection for mp3 when fallback disabled, got score=%d", score)
	}
}

func TestTierBasedScoreNoTiersFallback(t *testing.T) {
	cfg := scoringConfig{fallbackEnabled: true}

	score, ok := tierBasedScore(".flac", 0, cfg)
	if !ok || score != 20 {
		t.Errorf("expected fallback score 20 for flac with no tiers, got %d ok=%v", score, ok)
	}
}

func TestQueueScore(t *testing.T) {
	tests := []struct {
		queueLen int
		want     int
	}{
		{0, 15},
		{1, 7},
		{2, 5},
		{5, 2},
		{14, 1},
		{15, 0},
	}

	for _, tt := range tests {
		got := queueScore(tt.queueLen)
		if got != tt.want {
			t.Errorf("queueScore(%d) = %d, want %d", tt.queueLen, got, tt.want)
		}
	}
}

func TestScoreCandidatesExcludesCooledDown(t *testing.T) {
	results := []slskd.SearchResult{
		{
			Username:          "banned_user",
			HasFreeUploadSlot: true,
			Files: []slskd.SearchFile{
				{Filename: "music/Artist - Track.flac", Size: 30000000},
			},
		},
		{
			Username:          "good_user",
			HasFreeUploadSlot: true,
			Files: []slskd.SearchFile{
				{Filename: "music/Artist - Track.mp3", Size: 8000000, BitRate: 320},
			},
		},
	}

	ac := &fakeAvailability{
		blocked:    map[string]bool{},
		cooledDown: map[string]bool{"banned_user": true},
	}

	track := &models.Track{Title: "Track", ArtistName: "Artist"}
	scored := scoreCandidates(results, track, ac, defaultCfg)

	if len(scored) != 1 {
		t.Fatalf("expected 1 result (cooled down user excluded), got %d", len(scored))
	}
	if scored[0].username != "good_user" {
		t.Errorf("expected good_user, got %s", scored[0].username)
	}
}

func TestScoreCandidatesArtistBonus(t *testing.T) {
	results := []slskd.SearchResult{
		{
			Username:          "user1",
			HasFreeUploadSlot: true,
			Files: []slskd.SearchFile{
				{Filename: "music/SomeArtist - Track.mp3", Size: 8000000, BitRate: 320},
				{Filename: "music/Other - Track.mp3", Size: 8000000, BitRate: 320},
			},
		},
	}

	track := &models.Track{Title: "Track", ArtistName: "SomeArtist"}
	scored := scoreCandidates(results, track, nil, defaultCfg)

	if len(scored) != 2 {
		t.Fatalf("expected 2 results, got %d", len(scored))
	}
	if scored[0].score <= scored[1].score {
		t.Errorf("expected artist-matching file to score higher: %d vs %d", scored[0].score, scored[1].score)
	}
}

func TestScoreCandidatesFreeSlotBonus(t *testing.T) {
	results := []slskd.SearchResult{
		{
			Username:          "free_user",
			HasFreeUploadSlot: true,
			Files: []slskd.SearchFile{
				{Filename: "music/Artist - Track.mp3", Size: 8000000, BitRate: 320},
			},
		},
		{
			Username:          "busy_user",
			HasFreeUploadSlot: false,
			QueueLength:       10,
			Files: []slskd.SearchFile{
				{Filename: "music/Artist - Track.mp3", Size: 8000000, BitRate: 320},
			},
		},
	}

	track := &models.Track{Title: "Track", ArtistName: "Artist"}
	scored := scoreCandidates(results, track, nil, defaultCfg)

	if len(scored) != 2 {
		t.Fatalf("expected 2 results, got %d", len(scored))
	}
	if scored[0].username != "free_user" {
		t.Errorf("expected free_user first (free slot + queue bonus), got %s", scored[0].username)
	}
}

func TestStaleTimeoutForState(t *testing.T) {
	tests := []struct {
		state string
		want  time.Duration
	}{
		{"InProgress", 5 * time.Minute},
		{"Initializing", 5 * time.Minute},
		{"Queued, Remotely", 30 * time.Minute},
		{"Queued, Locally", 30 * time.Minute},
		{"Requested", 10 * time.Minute},
		{"SomeUnknownState", 5 * time.Minute},
	}

	for _, tt := range tests {
		got := staleTimeoutForState(tt.state)
		if got != tt.want {
			t.Errorf("staleTimeoutForState(%q) = %v, want %v", tt.state, got, tt.want)
		}
	}
}

func TestFallbackScoreNeverExceedsTierScores(t *testing.T) {
	cfg := scoringConfig{
		tiers: []models.QualityTier{
			{Format: "flac", Label: "FLAC"},
			{Format: "mp3", MinBitrate: 320, Label: "MP3 320"},
		},
		fallbackEnabled: true,
	}

	flacScore, _ := tierBasedScore(".flac", 0, cfg)
	mp3Score, _ := tierBasedScore(".mp3", 320, cfg)
	oggScore, _ := tierBasedScore(".ogg", 320, cfg)

	if oggScore >= mp3Score {
		t.Errorf("fallback ogg score (%d) should be less than tier mp3 score (%d)", oggScore, mp3Score)
	}
	if mp3Score >= flacScore {
		t.Errorf("tier mp3 score (%d) should be less than tier flac score (%d)", mp3Score, flacScore)
	}
}

func TestScoringBalance(t *testing.T) {
	cfg := scoringConfig{
		tiers: []models.QualityTier{
			{Format: "flac", Label: "FLAC"},
			{Format: "mp3", MinBitrate: 320, Label: "MP3 320"},
			{Format: "mp3", MinBitrate: 256, Label: "MP3 256"},
		},
		fallbackEnabled: true,
	}

	type source struct {
		ext         string
		bitRate     int
		hasArtist   bool
		freeSlot    bool
		queueLength int
	}

	score := func(s source) int {
		q, _ := tierBasedScore(s.ext, s.bitRate, cfg)
		total := q
		if s.hasArtist {
			total += 20
		}
		if s.freeSlot {
			total += 10
		}
		total += queueScore(s.queueLength)
		return total
	}

	tests := []struct {
		name   string
		better source
		worse  source
	}{
		{
			name:   "higher tier always beats lower tier, same availability",
			better: source{ext: ".flac", hasArtist: true, freeSlot: true, queueLength: 0},
			worse:  source{ext: ".mp3", bitRate: 320, hasArtist: true, freeSlot: true, queueLength: 0},
		},
		{
			name:   "higher tier wins even without artist match vs lower tier with artist",
			better: source{ext: ".flac", hasArtist: false, freeSlot: true, queueLength: 0},
			worse:  source{ext: ".mp3", bitRate: 320, hasArtist: true, freeSlot: true, queueLength: 0},
		},
		{
			name:   "one tier gap can be overcome by all bonuses combined",
			better: source{ext: ".mp3", bitRate: 320, hasArtist: true, freeSlot: true, queueLength: 0},
			worse:  source{ext: ".flac", hasArtist: false, freeSlot: false, queueLength: 5},
		},
		{
			name:   "artist match tips tie within same tier",
			better: source{ext: ".mp3", bitRate: 320, hasArtist: true, freeSlot: false, queueLength: 5},
			worse:  source{ext: ".mp3", bitRate: 320, hasArtist: false, freeSlot: false, queueLength: 5},
		},
		{
			name:   "free slot tips tie within same tier and artist",
			better: source{ext: ".mp3", bitRate: 320, hasArtist: true, freeSlot: true, queueLength: 5},
			worse:  source{ext: ".mp3", bitRate: 320, hasArtist: true, freeSlot: false, queueLength: 5},
		},
		{
			name:   "empty queue tips tie within same tier and artist",
			better: source{ext: ".flac", hasArtist: true, freeSlot: false, queueLength: 0},
			worse:  source{ext: ".flac", hasArtist: true, freeSlot: false, queueLength: 10},
		},
		{
			name:   "two tier gap cannot be overcome by all bonuses combined",
			better: source{ext: ".flac", hasArtist: false, freeSlot: false, queueLength: 15},
			worse:  source{ext: ".mp3", bitRate: 256, hasArtist: true, freeSlot: true, queueLength: 0},
		},
		{
			name:   "fallback format loses to lowest tier at equal availability",
			better: source{ext: ".mp3", bitRate: 256, hasArtist: true, freeSlot: true, queueLength: 0},
			worse:  source{ext: ".ogg", bitRate: 320, hasArtist: true, freeSlot: true, queueLength: 0},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			betterScore := score(tt.better)
			worseScore := score(tt.worse)
			if betterScore <= worseScore {
				t.Errorf("expected %q (%d) > %q (%d)",
					tt.name, betterScore, "worse", worseScore)
			}
		})
	}
}

func TestMatchesNegativeKeyword(t *testing.T) {
	tests := []struct {
		filename string
		keywords []string
		want     bool
	}{
		{"music/artist - track (acapella).flac", []string{"acapella"}, true},
		{"music/artist - track (acapella).flac", []string{"Acapella"}, true},
		{"music/artist - track.flac", []string{"acapella"}, false},
		{"music/artist - track (acapella remix).mp3", []string{"acapella", "instrumental"}, true},
		{"music/artist - track (instrumental).mp3", []string{"acapella", "instrumental"}, true},
		{"music/artist - track.mp3", []string{"acapella", "instrumental"}, false},
		{"music/artist - track.flac", nil, false},
		{"music/artist - track.flac", []string{}, false},
	}

	for _, tt := range tests {
		got := matchesNegativeKeyword(tt.filename, tt.keywords)
		if got != tt.want {
			t.Errorf("matchesNegativeKeyword(%q, %v) = %v, want %v", tt.filename, tt.keywords, got, tt.want)
		}
	}
}

func TestScoreCandidatesExcludesNegativeKeywords(t *testing.T) {
	results := []slskd.SearchResult{
		{
			Username:          "user1",
			HasFreeUploadSlot: true,
			Files: []slskd.SearchFile{
				{Filename: "music/Artist - Track (Acapella).flac", Size: 30000000},
				{Filename: "music/Artist - Track.flac", Size: 30000000},
			},
		},
	}

	track := &models.Track{Title: "Track", ArtistName: "Artist"}
	cfg := scoringConfig{
		fallbackEnabled:  true,
		negativeKeywords: []string{"acapella"},
		excludeNegative:  true,
	}
	scored := scoreCandidates(results, track, nil, cfg)

	if len(scored) != 1 {
		t.Fatalf("expected 1 result (acapella excluded), got %d", len(scored))
	}
	if scored[0].file.Filename != "music/Artist - Track.flac" {
		t.Errorf("expected non-acapella file, got %s", scored[0].file.Filename)
	}
}

func TestScoreCandidatesReturnsNegativeKeywordsWhenNotExcluding(t *testing.T) {
	results := []slskd.SearchResult{
		{
			Username:          "user1",
			HasFreeUploadSlot: true,
			Files: []slskd.SearchFile{
				{Filename: "music/Artist - Track (Acapella).flac", Size: 30000000},
				{Filename: "music/Artist - Track.flac", Size: 30000000},
			},
		},
	}

	track := &models.Track{Title: "Track", ArtistName: "Artist"}
	cfg := scoringConfig{
		fallbackEnabled:  true,
		negativeKeywords: []string{"acapella"},
		excludeNegative:  false,
	}
	scored := scoreCandidates(results, track, nil, cfg)

	if len(scored) != 2 {
		t.Fatalf("expected 2 results (manual search keeps negative matches), got %d", len(scored))
	}
}

func TestPickBestFileRequiresArtistMatch(t *testing.T) {
	results := []slskd.SearchResult{
		{
			Username:          "wrong_artist_user",
			HasFreeUploadSlot: true,
			Files: []slskd.SearchFile{
				{Filename: "music/WrongArtist/Dreams.flac", Size: 30000000},
			},
		},
		{
			Username:          "correct_artist_user",
			HasFreeUploadSlot: false,
			QueueLength:       5,
			Files: []slskd.SearchFile{
				{Filename: "music/Fleetwood Mac/Rumours/Dreams.mp3", Size: 8000000, BitRate: 320},
			},
		},
	}

	track := &models.Track{Title: "Dreams", ArtistName: "Fleetwood Mac"}
	best := pickBestFile(results, track, nil, defaultCfg)

	if best == nil {
		t.Fatal("expected a result")
	}
	if best.username != "correct_artist_user" {
		t.Errorf("expected correct_artist_user, got %s", best.username)
	}
}

func TestPickBestFileRejectsWrongArtist(t *testing.T) {
	results := []slskd.SearchResult{
		{
			Username:          "wrong_artist",
			HasFreeUploadSlot: true,
			Files: []slskd.SearchFile{
				{Filename: "music/SomeoneElse/Dreams.flac", Size: 30000000},
			},
		},
	}

	track := &models.Track{Title: "Dreams", ArtistName: "Fleetwood Mac"}
	best := pickBestFile(results, track, nil, defaultCfg)

	if best != nil {
		t.Errorf("expected nil (wrong artist should never match in auto-download), got %s", best.username)
	}
}

func TestPickBestFileRejectsFlatLibrary(t *testing.T) {
	results := []slskd.SearchResult{
		{
			Username:          "flat_library_user",
			HasFreeUploadSlot: true,
			Files: []slskd.SearchFile{
				{Filename: "music/downloads/Dreams.flac", Size: 30000000},
			},
		},
	}

	track := &models.Track{Title: "Dreams", ArtistName: "Fleetwood Mac"}
	best := pickBestFile(results, track, nil, defaultCfg)

	if best != nil {
		t.Errorf("expected nil (no artist in path, auto-download requires artist match), got %s", best.username)
	}
}

func TestInferExt(t *testing.T) {
	tests := []struct {
		name string
		want string
	}{
		{"music/artist - track.flac", ".flac"},
		{"@@user\\music\\track.mp3", ".mp3"},
		{"no_extension", ""},
		{"path/to/file.wav", ".wav"},
	}

	for _, tt := range tests {
		got := inferExt(tt.name)
		if got != tt.want {
			t.Errorf("inferExt(%q) = %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestScoreCandidatesIncludeAllKeepsUnrelatedResults(t *testing.T) {
	// Manual search sets includeAll: every file slskd returns must survive, even
	// when the user typed a custom query unrelated to the track's title/artist.
	// Regression for the "manual search always says No results found" bug, where a
	// custom query (e.g. "eminem") on a different track dropped every file.
	results := []slskd.SearchResult{
		{
			Username:          "user1",
			HasFreeUploadSlot: true,
			Files: []slskd.SearchFile{
				{Filename: "music/Eminem - Lose Yourself.flac", Size: 30000000},
				{Filename: "music/Eminem - Stan.mp3", Size: 8000000, BitRate: 320},
			},
		},
	}
	track := &models.Track{Title: "Bohemian Rhapsody", ArtistName: "Queen"}
	cfg := scoringConfig{fallbackEnabled: true, includeAll: true}
	scored := scoreCandidates(results, track, nil, cfg)
	if len(scored) != 2 {
		t.Fatalf("includeAll should keep all files regardless of title, got %d", len(scored))
	}
}

func TestScoreCandidatesDropsUnrelatedResultsWithoutIncludeAll(t *testing.T) {
	// The auto-download path (no includeAll) must still drop files whose name
	// doesn't contain the track title, so unattended downloads stay correct.
	results := []slskd.SearchResult{
		{
			Username: "user1",
			Files: []slskd.SearchFile{
				{Filename: "music/Eminem - Lose Yourself.flac", Size: 30000000},
			},
		},
	}
	track := &models.Track{Title: "Bohemian Rhapsody", ArtistName: "Queen"}
	scored := scoreCandidates(results, track, nil, defaultCfg)
	if len(scored) != 0 {
		t.Fatalf("auto path should drop title-mismatched files, got %d", len(scored))
	}
}

func TestScoreCandidatesIncludeAllKeepsLocked(t *testing.T) {
	// Locked files can't be downloaded, but manual search surfaces them (annotated)
	// rather than dropping them, so the user can see they exist.
	results := []slskd.SearchResult{
		{
			Username: "user1",
			Files: []slskd.SearchFile{
				{Filename: "music/Queen - Bohemian Rhapsody.flac", Size: 30000000, IsLocked: true},
			},
		},
	}
	track := &models.Track{Title: "Bohemian Rhapsody", ArtistName: "Queen"}
	cfg := scoringConfig{fallbackEnabled: true, includeAll: true}
	scored := scoreCandidates(results, track, nil, cfg)
	if len(scored) != 1 {
		t.Fatalf("includeAll should keep locked files, got %d", len(scored))
	}
	if !scored[0].file.IsLocked {
		t.Error("expected the surfaced file to be the locked one")
	}
}

func TestScoreCandidatesIncludeAllKeepsUnsupportedFormat(t *testing.T) {
	// A format Crate can't tag/score for auto-download should still appear in
	// manual results rather than vanishing.
	results := []slskd.SearchResult{
		{
			Username: "user1",
			Files: []slskd.SearchFile{
				{Filename: "music/Queen - Bohemian Rhapsody.aiff", Size: 30000000},
			},
		},
	}
	track := &models.Track{Title: "Bohemian Rhapsody", ArtistName: "Queen"}
	cfg := scoringConfig{fallbackEnabled: true, includeAll: true}
	scored := scoreCandidates(results, track, nil, cfg)
	if len(scored) != 1 {
		t.Fatalf("includeAll should keep unsupported-format files, got %d", len(scored))
	}
}

func TestScoreCandidatesLanguageFiltering(t *testing.T) {
	results := []slskd.SearchResult{
		{
			Username: "user1",
			Files: []slskd.SearchFile{
				{Filename: "music/Anirudh - Badass [Tamil].flac", Size: 30000000},
				{Filename: "music/Anirudh - Badass [Telugu].flac", Size: 30000000},
				{Filename: "music/Anirudh - Badass [Hindi].flac", Size: 30000000},
				{Filename: "music/Anirudh - Badass.flac", Size: 30000000},
			},
		},
	}
	cfg := scoringConfig{fallbackEnabled: true, requireArtist: true}

	// 1. All Languages (default / empty): accepts all
	trackAll := &models.Track{Title: "Badass", ArtistName: "Anirudh", ArtistLanguages: []string{}}
	scoredAll := scoreCandidates(results, trackAll, nil, cfg)
	if len(scoredAll) != 4 {
		t.Fatalf("AllLanguages should keep all 4 candidates, got %d", len(scoredAll))
	}

	// 2. Tamil-only artist: accepts only Tamil, rejects Telugu, Hindi, and unknown
	trackTamil := &models.Track{Title: "Badass", ArtistName: "Anirudh", ArtistLanguages: []string{"tamil"}}
	scoredTamil := scoreCandidates(results, trackTamil, nil, cfg)
	if len(scoredTamil) != 1 {
		t.Fatalf("Tamil-only should keep 1 candidate, got %d", len(scoredTamil))
	}
	if !strings.Contains(scoredTamil[0].file.Filename, "[Tamil]") {
		t.Errorf("Tamil-only candidate should be Tamil, got %s", scoredTamil[0].file.Filename)
	}

	// 3. Multi-language artist (Tamil and Telugu): accepts both, rejects Hindi and unknown
	trackMulti := &models.Track{Title: "Badass", ArtistName: "Anirudh", ArtistLanguages: []string{"tamil", "telugu"}}
	scoredMulti := scoreCandidates(results, trackMulti, nil, cfg)
	if len(scoredMulti) != 2 {
		t.Fatalf("Tamil and Telugu should keep 2 candidates, got %d", len(scoredMulti))
	}

	// 4. Unknown-language candidate is NOT automatically downloaded when specific language filter is set
	resultsUnknownOnly := []slskd.SearchResult{
		{
			Username: "user1",
			Files: []slskd.SearchFile{
				{Filename: "music/Anirudh - Badass.flac", Size: 30000000},
			},
		},
	}
	scoredUnknown := scoreCandidates(resultsUnknownOnly, trackTamil, nil, cfg)
	if len(scoredUnknown) != 0 {
		t.Errorf("Unknown candidate should not be auto-downloaded for Tamil-only artist, got %d", len(scoredUnknown))
	}
}

func TestFormatCandidatesLanguageAnnotation(t *testing.T) {
	candidates := []candidate{
		{
			username: "user1",
			file:     slskd.SearchFile{Filename: "music/Anirudh - Badass [Tamil].flac", Size: 30000000, BitRate: 0},
			score:    100,
		},
		{
			username: "user2",
			file:     slskd.SearchFile{Filename: "music/Anirudh - Badass [Telugu].flac", Size: 30000000, BitRate: 0},
			score:    95,
		},
	}
	track := &models.Track{
		Title:           "Badass",
		ArtistName:      "Anirudh",
		ArtistLanguages: []string{"tamil"},
	}

	// Test formatCandidates with database queries nil (no blacklist check)
	formatted := formatCandidates(candidates, nil, nil, track)
	if len(formatted) != 2 {
		t.Fatalf("expected 2 manual search results, got %d", len(formatted))
	}

	// Tamil candidate should match
	if formatted[0].LanguageMismatch {
		t.Errorf("Tamil result should not have LanguageMismatch = true")
	}
	if formatted[0].DetectedLanguage != "tamil" {
		t.Errorf("expected detected language 'tamil', got %q", formatted[0].DetectedLanguage)
	}

	// Telugu candidate should be marked as mismatch
	if !formatted[1].LanguageMismatch {
		t.Errorf("Telugu result for Tamil-only artist should have LanguageMismatch = true")
	}
	if formatted[1].DetectedLanguage != "telugu" {
		t.Errorf("expected detected language 'telugu', got %q", formatted[1].DetectedLanguage)
	}
}

type fakeArcodProvider struct {
	items       []arcod.TrackItem
	bestTrack   *arcod.TrackItem
	downloaded  map[int64]string
	downloadErr error
	enabled     bool
}

func (f *fakeArcodProvider) Search(ctx context.Context, query string) ([]arcod.TrackItem, error) {
	return f.items, nil
}

func (f *fakeArcodProvider) FindBestTrack(ctx context.Context, artistName, trackTitle string) (*arcod.TrackItem, error) {
	if f.downloadErr != nil {
		return nil, f.downloadErr
	}
	return f.bestTrack, nil
}

func (f *fakeArcodProvider) FindBestTrackMatch(ctx context.Context, q arcod.MatchQuery) (*arcod.TrackItem, error) {
	return f.FindBestTrack(ctx, q.Artist, q.Title)
}

func (f *fakeArcodProvider) DownloadTrack(ctx context.Context, trackID int64, quality int, destPath string) (int64, error) {
	if f.downloadErr != nil {
		return 0, f.downloadErr
	}
	if f.downloaded == nil {
		f.downloaded = make(map[int64]string)
	}
	f.downloaded[trackID] = destPath
	_ = os.WriteFile(destPath, []byte("fLaCdummy"), 0644)
	return 1000, nil
}

func (f *fakeArcodProvider) IsEnabled() bool {
	return f.enabled
}

func TestSanitizeFilename(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"Pink Floyd - Time", "Pink Floyd - Time"},
		{"AC/DC - Back in Black", "AC_DC - Back in Black"},
		{"Artist: Name? * <Test>", "Artist_ Name_ _ _Test_"},
	}
	for _, tt := range tests {
		got := sanitizeFilename(tt.in)
		if got != tt.want {
			t.Errorf("sanitizeFilename(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestScoreCandidatesRelaxedMatching(t *testing.T) {
	cfg := scoringConfig{
		tiers:           []models.QualityTier{{Format: "flac", Label: "FLAC"}},
		fallbackEnabled: false,
	}

	results := []slskd.SearchResult{
		{
			Username:          "peer1",
			HasFreeUploadSlot: true,
			Files: []slskd.SearchFile{
				{Filename: "Music/Beyonce/Lemonade/02 - Dont Hurt Yourself.flac", Size: 30000000, BitDepth: 24, SampleRate: 48000},
				{Filename: "Music/AR Rahman/Roja/01 - Chinna Chinna Aasai.flac", Size: 30000000},
				{Filename: "Music/SomeoneElse/01 - Everyone.flac", Size: 30000000},
			},
		},
	}

	t1 := &models.Track{Title: "Don't Hurt Yourself (Explicit)", ArtistName: "Beyoncé", AlbumTitle: "Lemonade"}
	if best := pickBestFile(results, t1, nil, cfg); best == nil || !strings.Contains(best.file.Filename, "Dont Hurt Yourself") {
		t.Errorf("expected relaxed diacritic/apostrophe/edition match, got %+v", best)
	}

	t2 := &models.Track{Title: "Chinna Chinna Aasai", ArtistName: "A.R. Rahman", AlbumTitle: "Roja"}
	if best := pickBestFile(results, t2, nil, cfg); best == nil || !strings.Contains(best.file.Filename, "Chinna Chinna Aasai") {
		t.Errorf("expected relaxed initialism match for A.R. Rahman, got %+v", best)
	}

	// Short title "One" must not false-match "Everyone"
	t3 := &models.Track{Title: "One", ArtistName: "SomeoneElse"}
	if best := pickBestFile(results, t3, nil, cfg); best != nil {
		t.Errorf("expected nil (One must not match Everyone), got %s", best.file.Filename)
	}
}

func TestScoreCandidatesPrefersHighestFLACAndAlbum(t *testing.T) {
	cfg := scoringConfig{
		tiers:           []models.QualityTier{{Format: "flac", Label: "FLAC"}},
		fallbackEnabled: false,
	}

	results := []slskd.SearchResult{
		{
			Username:          "user_16bit_free",
			HasFreeUploadSlot: true,
			QueueLength:       0,
			Files: []slskd.SearchFile{
				{Filename: "Music/Pink Floyd/The Dark Side of the Moon/04 - Time.flac", Size: 30000000, BitDepth: 16, SampleRate: 44100, Length: 420},
			},
		},
		{
			Username:          "user_24_192_live_free",
			HasFreeUploadSlot: true,
			QueueLength:       0,
			Files: []slskd.SearchFile{
				{Filename: "Music/Pink Floyd/Pulse/04 - Time (Live).flac", Size: 90000000, BitDepth: 24, SampleRate: 192000, Length: 420},
			},
		},
		{
			Username:          "user_24_96_studio",
			HasFreeUploadSlot: false,
			QueueLength:       1,
			Files: []slskd.SearchFile{
				{Filename: "Music/Pink Floyd/Other/04 - Time.flac", Size: 65000000, BitDepth: 24, SampleRate: 96000, Length: 420},
			},
		},
		{
			Username:          "user_24_192_studio",
			HasFreeUploadSlot: false,
			QueueLength:       2,
			Files: []slskd.SearchFile{
				{Filename: "Music/Pink Floyd/The Dark Side of the Moon/04 - Time.flac", Size: 95000000, BitDepth: 24, SampleRate: 192000, Length: 420},
			},
		},
	}

	track := &models.Track{
		Title:      "Time",
		ArtistName: "Pink Floyd",
		AlbumTitle: "The Dark Side of the Moon",
		DurationMs: 420000,
	}

	best := pickBestFile(results, track, nil, cfg)
	if best == nil {
		t.Fatal("expected a candidate")
	}
	if best.username != "user_24_192_studio" {
		t.Errorf("expected 24-bit/192kHz studio FLAC (user_24_192_studio), got %s (%s)", best.username, best.file.Filename)
	}
}

func TestScoreCandidatesTieBreaksByBitDepthSampleRateSize(t *testing.T) {
	cfg := scoringConfig{
		tiers:           []models.QualityTier{{Format: "flac", Label: "FLAC"}},
		fallbackEnabled: false,
	}
	results := []slskd.SearchResult{
		{
			Username:          "smaller",
			HasFreeUploadSlot: true,
			Files: []slskd.SearchFile{
				{Filename: "Music/Artist/Album/Track.flac", Size: 20000000, BitDepth: 16, SampleRate: 44100},
			},
		},
		{
			Username:          "larger",
			HasFreeUploadSlot: true,
			Files: []slskd.SearchFile{
				{Filename: "Music/Artist/Album/Track.flac", Size: 35000000, BitDepth: 16, SampleRate: 44100},
			},
		},
	}
	track := &models.Track{Title: "Track", ArtistName: "Artist", AlbumTitle: "Album"}
	best := pickBestFile(results, track, nil, cfg)
	if best == nil || best.username != "larger" {
		t.Errorf("expected tie-break to larger size, got %+v", best)
	}
}

type noopTestOrganizer struct{}

func (o *noopTestOrganizer) Organize(track *models.Track) error { return nil }

func newPriorityTestService(t *testing.T, slskdHandler http.HandlerFunc, fa *fakeArcodProvider) (*Service, *db.Queries, int64) {
	t.Helper()
	database, err := db.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	q := db.NewQueries(database)

	artist := &models.Artist{Name: "Test Artist", Provider: "test", ProviderID: "ar1", Status: models.ArtistStatusWatched}
	if err := q.CreateArtist(artist); err != nil {
		t.Fatal(err)
	}
	album := &models.Album{ArtistID: artist.ID, Title: "Test Album", Provider: "test", ProviderID: "al1", RecordType: "album", Status: models.AlbumStatusWatched}
	if err := q.CreateAlbum(album); err != nil {
		t.Fatal(err)
	}
	track := &models.Track{AlbumID: album.ID, Title: "Test Track", TrackNumber: 1, DiscNumber: 1, DurationMs: 200000, Provider: "test", ProviderID: "tr1", Status: models.TrackStatusWanted}
	if err := q.CreateTrack(track); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(slskdHandler)
	t.Cleanup(srv.Close)

	dl := NewService(q, slskd.NewClient(srv.URL, "key"), &noopTestOrganizer{}, nil)
	dl.SetDownloadsDir(t.TempDir())
	dl.SetSyncMode(true)
	if fa != nil {
		dl.SetArcod(fa)
	}
	return dl, q, track.ID
}

func TestValidateSourcePriority(t *testing.T) {
	got, err := ValidateSourcePriority(`["slskd","arcod"]`)
	if err != nil || len(got) != 2 || got[0] != "slskd" || got[1] != "arcod" {
		t.Fatalf("unexpected ValidateSourcePriority result: %v, err=%v", got, err)
	}
	got, err = ValidateSourcePriority(`["slskd"]`)
	if err != nil || len(got) != 2 || got[0] != "slskd" || got[1] != "arcod" {
		t.Fatalf("expected omitted source appended, got %v, err=%v", got, err)
	}
	if _, err := ValidateSourcePriority(`["invalid"]`); err == nil {
		t.Error("expected error for unknown source")
	}
	if _, err := ValidateSourcePriority(`[]`); err == nil {
		t.Error("expected error for empty priority list")
	}
}

func TestDownloadSourcePriority_SlskdFirstWithArcodFallback(t *testing.T) {
	var slskdSearches int
	handler := func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/api/v0/searches"):
			slskdSearches++
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "s-1"})
		case r.Method == "GET" && strings.Contains(r.URL.Path, "/api/v0/searches/s-1"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "s-1", "isComplete": true, "responses": []any{},
			})
		case r.Method == "DELETE":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}

	fa := &fakeArcodProvider{
		enabled:   true,
		bestTrack: &arcod.TrackItem{ID: 77, Title: "Test Track", Artist: "Test Artist"},
	}
	dl, q, trackID := newPriorityTestService(t, handler, fa)
	_ = q.SetSetting("download_source_priority", `["slskd","arcod"]`)
	_ = q.EnqueueDownload(trackID)

	items, _ := q.ListDownloads("pending")
	if err := dl.process(context.Background(), items[0]); err != nil {
		t.Fatal(err)
	}
	if slskdSearches != 1 {
		t.Fatalf("expected slskd search to run first, got %d searches", slskdSearches)
	}
	if len(fa.downloaded) != 0 {
		t.Fatalf("expected arcod NOT to download yet while slskd search is pending")
	}

	// Polling empty slskd search should fall back to Arcod and complete.
	searching, _ := q.ListDownloads("searching")
	if len(searching) != 1 {
		t.Fatalf("expected 1 searching item, got %d", len(searching))
	}
	if err := dl.checkSearch(context.Background(), searching[0]); err != nil {
		t.Fatal(err)
	}
	if fa.downloaded[77] == "" {
		t.Errorf("expected fallback download via arcod track 77")
	}
	done, _ := q.ListDownloads("complete")
	if len(done) != 1 {
		t.Errorf("expected 1 complete download after arcod fallback, got %d", len(done))
	}
}

func TestDownloadSourceDisable_SlskdDisabledAndArcodDisabled(t *testing.T) {
	var slskdCalls int
	handler := func(w http.ResponseWriter, r *http.Request) {
		slskdCalls++
		w.WriteHeader(http.StatusInternalServerError)
	}

	fa := &fakeArcodProvider{
		enabled: true,
		items:   []arcod.TrackItem{{ID: 88, Title: "Test Track", Artist: "Test Artist", Streamable: true, Duration: 200}},
	}
	dl, q, trackID := newPriorityTestService(t, handler, fa)

	// 1) Disable slskd -> GetProgress, process, and manual search work without hitting slskd.
	_ = q.SetSetting("slskd_enabled", "false")
	if _, err := dl.GetProgress(context.Background()); err != nil {
		t.Fatalf("GetProgress should not fail when slskd is disabled: %v", err)
	}
	searchID, _, err := dl.StartManualSearch(context.Background(), trackID, "")
	if err != nil || searchID != arcodOnlySearchID {
		t.Fatalf("expected arcod-only manual search id, got %q err=%v", searchID, err)
	}
	pollResp, err := dl.PollManualSearch(context.Background(), trackID, searchID)
	if err != nil || !pollResp.IsComplete || len(pollResp.Results) != 1 {
		t.Fatalf("expected 1 completed arcod manual result, got %+v err=%v", pollResp, err)
	}
	_ = q.EnqueueDownload(trackID)
	items, _ := q.ListDownloads("pending")
	if err := dl.process(context.Background(), items[0]); err != nil {
		t.Fatal(err)
	}
	failed, _ := q.ListDownloads("failed")
	if len(failed) != 1 {
		t.Fatalf("expected immediate failed download when arcod has no match and slskd is disabled, got %d", len(failed))
	}
	if slskdCalls != 0 {
		t.Errorf("expected 0 slskd HTTP calls when slskd is disabled, got %d", slskdCalls)
	}

	// 2) Also disable arcod -> both disabled fails cleanly and manual search errors.
	_ = q.SetSetting("arcod_enabled", "false")
	if _, _, err := dl.StartManualSearch(context.Background(), trackID, ""); err == nil {
		t.Error("expected StartManualSearch error when all sources disabled")
	}
	_ = q.ReenqueueDownload(trackID)
	items, _ = q.ListDownloads("pending")
	if err := dl.process(context.Background(), items[0]); err != nil {
		t.Fatal(err)
	}
	failed, _ = q.ListDownloads("failed")
	if len(failed) == 0 || failed[0].Error == nil || !strings.Contains(*failed[0].Error, "disabled") {
		t.Errorf("expected 'disabled' failure message when both sources disabled, got %+v", failed)
	}
}

func TestPollManualSearchOrdersBySourcePriority(t *testing.T) {
	handler := func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":         "s-prio",
			"isComplete": true,
			"fileCount":  1,
			"responses": []map[string]any{
				{
					"username":          "soulseek-peer",
					"hasFreeUploadSlot": true,
					"files": []map[string]any{
						{"filename": "Test Artist/Test Album/01 - Test Track.flac", "size": 30000000},
					},
				},
			},
		})
	}
	fa := &fakeArcodProvider{
		enabled: true,
		items:   []arcod.TrackItem{{ID: 99, Title: "Test Track", Artist: "Test Artist", Streamable: true, Duration: 200}},
	}
	dl, q, trackID := newPriorityTestService(t, handler, fa)

	// Default (arcod first)
	resp, err := dl.PollManualSearch(context.Background(), trackID, "s-prio")
	if err != nil || len(resp.Results) != 2 {
		t.Fatalf("expected 2 results, got %+v err=%v", resp, err)
	}
	if !strings.HasPrefix(resp.Results[0].Username, "arcod") {
		t.Errorf("expected arcod first by default, got %q", resp.Results[0].Username)
	}

	// Slskd first
	_ = q.SetSetting("download_source_priority", `["slskd","arcod"]`)
	resp, err = dl.PollManualSearch(context.Background(), trackID, "s-prio")
	if err != nil || len(resp.Results) != 2 {
		t.Fatalf("expected 2 results, got %+v err=%v", resp, err)
	}
	if resp.Results[0].Username != "soulseek-peer" {
		t.Errorf("expected soulseek-peer first when slskd priority is higher, got %q", resp.Results[0].Username)
	}
}

func TestArcodRateLimitDefersWithoutBurningAttemptAndPausesTick(t *testing.T) {
	handler := func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("unexpected slskd request %s %s during arcod rate limit", r.Method, r.URL.Path)
	}
	fa := &fakeArcodProvider{
		enabled: true,
		downloadErr: &arcod.RateLimitError{
			RetryAfter: 60 * time.Second,
			Message:    `search failed (429): {"success":false,"error":"Too many searches","retryAfterSeconds":60}`,
		},
	}
	dl, q, trackID := newPriorityTestService(t, handler, fa)

	// Add a second track so we verify tick pauses remaining pending items instead of failing them too.
	albums, _ := q.ListAlbumsByArtist(1)
	track2 := &models.Track{AlbumID: albums[0].ID, Title: "Second Track", TrackNumber: 2, DiscNumber: 1, DurationMs: 180000, Provider: "test", ProviderID: "tr2", Status: models.TrackStatusWanted}
	if err := q.CreateTrack(track2); err != nil {
		t.Fatal(err)
	}
	_ = q.EnqueueDownload(trackID)
	_ = q.EnqueueDownload(track2.ID)

	dl.tick(context.Background())

	failed, _ := q.ListDownloads("failed")
	pending, _ := q.ListDownloads("pending")
	if len(failed) != 1 {
		t.Fatalf("expected 1 deferred item and 1 paused pending item, got failed=%d pending=%d", len(failed), len(pending))
	}
	if len(pending) != 1 {
		t.Fatalf("expected second track to stay pending during cooldown pause, got %d", len(pending))
	}
	if failed[0].Attempts != 0 {
		t.Errorf("expected Attempts=0 (not burned on 429 rate limit), got %d", failed[0].Attempts)
	}
	if failed[0].NextRetryAt == nil {
		t.Fatal("expected NextRetryAt set for deferred retry")
	}
	retryAt, err := time.Parse(time.RFC3339, *failed[0].NextRetryAt)
	if err != nil {
		t.Fatal(err)
	}
	delta := time.Until(retryAt)
	if delta < 50*time.Second || delta > 70*time.Second {
		t.Errorf("expected deferred retry around ~62s, got %v", delta)
	}
}

type blockingArcodProvider struct {
	mu           sync.Mutex
	started      map[int64]chan struct{}
	releaseBlock chan struct{}
	downloaded   map[int64]bool
	canceled     map[int64]bool
}

func newBlockingArcodProvider() *blockingArcodProvider {
	return &blockingArcodProvider{
		started:      make(map[int64]chan struct{}),
		releaseBlock: make(chan struct{}),
		downloaded:   make(map[int64]bool),
		canceled:     make(map[int64]bool),
	}
}

func (b *blockingArcodProvider) Search(ctx context.Context, query string) ([]arcod.TrackItem, error) {
	return nil, nil
}
func (b *blockingArcodProvider) FindBestTrack(ctx context.Context, artistName, trackTitle string) (*arcod.TrackItem, error) {
	return &arcod.TrackItem{ID: 100, Title: trackTitle, Artist: artistName}, nil
}
func (b *blockingArcodProvider) FindBestTrackMatch(ctx context.Context, q arcod.MatchQuery) (*arcod.TrackItem, error) {
	b.mu.Lock()
	id := int64(len(b.started) + 101)
	ch := make(chan struct{})
	b.started[id] = ch
	b.mu.Unlock()
	return &arcod.TrackItem{ID: id, Title: q.Title, Artist: q.Artist}, nil
}
func (b *blockingArcodProvider) DownloadTrack(ctx context.Context, trackID int64, quality int, destPath string) (int64, error) {
	b.mu.Lock()
	ch := b.started[trackID]
	b.mu.Unlock()
	if ch != nil {
		select {
		case <-ch:
		default:
			close(ch)
		}
	}

	select {
	case <-ctx.Done():
		b.mu.Lock()
		b.canceled[trackID] = true
		b.mu.Unlock()
		return 0, ctx.Err()
	case <-b.releaseBlock:
		b.mu.Lock()
		b.downloaded[trackID] = true
		b.mu.Unlock()
		_ = os.WriteFile(destPath, []byte("fLaCdummy"), 0644)
		return 1000, nil
	}
}
func (b *blockingArcodProvider) IsEnabled() bool {
	return true
}

func TestParallelDownloadsConcurrencyAndCancellation(t *testing.T) {
	bp := newBlockingArcodProvider()
	handler := func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}

	database, err := db.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	q := db.NewQueries(database)

	artist := &models.Artist{Name: "Artist", Provider: "test", ProviderID: "a1", Status: models.ArtistStatusWatched}
	_ = q.CreateArtist(artist)
	album := &models.Album{ArtistID: artist.ID, Title: "Album", Provider: "test", ProviderID: "al1", RecordType: "album", Status: models.AlbumStatusWatched}
	_ = q.CreateAlbum(album)

	tr1 := &models.Track{AlbumID: album.ID, Title: "Track 1", TrackNumber: 1, DiscNumber: 1, Provider: "test", ProviderID: "t1", Status: models.TrackStatusWanted}
	tr2 := &models.Track{AlbumID: album.ID, Title: "Track 2", TrackNumber: 2, DiscNumber: 1, Provider: "test", ProviderID: "t2", Status: models.TrackStatusWanted}
	tr3 := &models.Track{AlbumID: album.ID, Title: "Track 3", TrackNumber: 3, DiscNumber: 1, Provider: "test", ProviderID: "t3", Status: models.TrackStatusWanted}
	_ = q.CreateTrack(tr1)
	_ = q.CreateTrack(tr2)
	_ = q.CreateTrack(tr3)

	srv := httptest.NewServer(http.HandlerFunc(handler))
	t.Cleanup(srv.Close)

	dl := NewService(q, slskd.NewClient(srv.URL, "key"), &noopTestOrganizer{}, nil)
	dl.SetDownloadsDir(t.TempDir())
	dl.SetArcod(bp)
	dl.SetSyncMode(false) // parallel mode

	_ = q.SetSetting("max_concurrent_downloads", "2")
	_ = q.EnqueueDownload(tr1.ID)
	_ = q.EnqueueDownload(tr2.ID)
	_ = q.EnqueueDownload(tr3.ID)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Initial tick should pick 2 items (concurrency limit = 2)
	dl.tick(ctx)

	// Wait for 2 jobs to transition to downloading
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		downloading, _ := q.ListDownloads("downloading")
		if len(downloading) == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if count := dl.ActiveJobCount(); count != 2 {
		t.Fatalf("expected 2 active parallel jobs, got %d", count)
	}

	// In DB, 2 downloads should be downloading, and 1 should remain pending
	downloading, _ := q.ListDownloads("downloading")
	pending, _ := q.ListDownloads("pending")
	if len(downloading) != 2 {
		t.Fatalf("expected 2 downloading items in DB, got %d", len(downloading))
	}
	if len(pending) != 1 {
		t.Fatalf("expected 1 remaining pending item in DB, got %d", len(pending))
	}

	// Cancel one of the active downloads
	firstActive := downloading[0]
	dl.CancelTransfer(ctx, &firstActive)

	// Wait for cancellation to register
	time.Sleep(50 * time.Millisecond)

	bp.mu.Lock()
	canceledCount := len(bp.canceled)
	bp.mu.Unlock()
	if canceledCount != 1 {
		t.Errorf("expected 1 canceled Arcod download, got %d", canceledCount)
	}

	// Release block so running job can finish
	close(bp.releaseBlock)
	dl.WaitActive()

	// After release, 1 job finished, 1 canceled. Pending track (tr3) should now be picked on next tick
	dl.tick(ctx)
	dl.WaitActive()

	complete, _ := q.ListDownloads("complete")
	if len(complete) < 1 {
		t.Errorf("expected at least 1 completed download, got %d", len(complete))
	}
}

func TestGetMaxConcurrentDownloadsSetting(t *testing.T) {
	database, err := db.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	q := db.NewQueries(database)
	dl := NewService(q, nil, &noopTestOrganizer{}, nil)

	// Default seeded by migration 015 is 3
	if n := dl.getMaxConcurrent(); n != 3 {
		t.Errorf("expected default 3, got %d", n)
	}

	// When max_concurrent_downloads is cleared, max_concurrent_slskd fallback is used
	_ = q.SetSetting("max_concurrent_downloads", "")
	_ = q.SetSetting("max_concurrent_slskd", "7")
	if n := dl.getMaxConcurrent(); n != 7 {
		t.Errorf("expected 7 from slskd, got %d", n)
	}

	// When max_concurrent_downloads is set, it takes priority
	_ = q.SetSetting("max_concurrent_downloads", "4")
	if n := dl.getMaxConcurrent(); n != 4 {
		t.Errorf("expected 4 from max_concurrent_downloads, got %d", n)
	}

	// Invalid value falls back
	_ = q.SetSetting("max_concurrent_downloads", "-1")
	if n := dl.getMaxConcurrent(); n != 7 {
		t.Errorf("expected 7 fallback from invalid value, got %d", n)
	}
}

type queryRecordingArcodProvider struct {
	fakeArcodProvider
	mu            sync.Mutex
	queries       []string
	matchQueries  []arcod.MatchQuery
	searchResults map[string][]arcod.TrackItem
}

func (q *queryRecordingArcodProvider) Search(ctx context.Context, query string) ([]arcod.TrackItem, error) {
	q.mu.Lock()
	q.queries = append(q.queries, query)
	res := q.searchResults[query]
	q.mu.Unlock()
	return res, nil
}

func (q *queryRecordingArcodProvider) FindBestTrackMatch(ctx context.Context, mq arcod.MatchQuery) (*arcod.TrackItem, error) {
	q.mu.Lock()
	q.matchQueries = append(q.matchQueries, mq)
	q.mu.Unlock()
	return q.bestTrack, nil
}

func TestArcodPassesTrackAndDiscNumbersAndManualCustomQuery(t *testing.T) {
	handler := func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}
	database, err := db.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	q := db.NewQueries(database)
	_ = q.SetSetting("slskd_enabled", "false")

	artist := &models.Artist{Name: "Fujii Kaze", Provider: "test", ProviderID: "ar-fk", Status: models.ArtistStatusWatched}
	_ = q.CreateArtist(artist)
	album := &models.Album{ArtistID: artist.ID, Title: "LOVE ALL SERVE ALL", Provider: "test", ProviderID: "al-lasa", RecordType: "album", Status: models.AlbumStatusWatched}
	_ = q.CreateAlbum(album)
	track := &models.Track{
		AlbumID:     album.ID,
		Title:       "Kirari",
		TrackNumber: 1,
		DiscNumber:  1,
		DurationMs:  227000,
		Provider:    "test",
		ProviderID:  "tr-kirari",
		Status:      models.TrackStatusWanted,
	}
	_ = q.CreateTrack(track)

	srv := httptest.NewServer(http.HandlerFunc(handler))
	t.Cleanup(srv.Close)

	rec := &queryRecordingArcodProvider{
		fakeArcodProvider: fakeArcodProvider{
			enabled:   true,
			bestTrack: &arcod.TrackItem{ID: 777, Title: "きらり", Artist: "Fujii Kaze"},
		},
		searchResults: map[string][]arcod.TrackItem{
			"Fujii Kaze LOVE ALL SERVE ALL": {
				{ID: 777, Title: "きらり", Artist: "Fujii Kaze", Album: "LOVE ALL SERVE ALL", TrackNumber: 1, Duration: 227, MaximumBitDepth: 24, MaximumSamplingRate: 48, Streamable: true},
				{ID: 778, Title: "まつり", Artist: "Fujii Kaze", Album: "LOVE ALL SERVE ALL", TrackNumber: 2, Duration: 225, MaximumBitDepth: 24, MaximumSamplingRate: 48, Streamable: true},
			},
			"きらり": {
				{ID: 777, Title: "きらり", Artist: "Fujii Kaze", Album: "LOVE ALL SERVE ALL", TrackNumber: 1, Duration: 227, MaximumBitDepth: 24, MaximumSamplingRate: 48, Streamable: true},
			},
		},
	}

	dl := NewService(q, slskd.NewClient(srv.URL, "key"), &noopTestOrganizer{}, nil)
	dl.SetDownloadsDir(t.TempDir())
	dl.SetArcod(rec)
	dl.SetSyncMode(true)

	// 1. Default manual search on "Kirari" falls back to album query when "Fujii Kaze Kirari" returns empty
	searchID, _, err := dl.StartManualSearch(context.Background(), track.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	resp, err := dl.PollManualSearch(context.Background(), track.ID, searchID)
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Results) != 2 {
		t.Fatalf("expected 2 fallback album results from arcod, got %d", len(resp.Results))
	}
	if !strings.Contains(resp.Results[0].Filename, "arcod:777/") {
		t.Errorf("expected track 1 (arcod:777) ranked first, got %s", resp.Results[0].Filename)
	}
	dl.CleanupSearch(context.Background(), searchID)

	// 2. Custom query ("きらり") is forwarded to Arcod directly without reusing stale cache
	searchID2, q2, err := dl.StartManualSearch(context.Background(), track.ID, "きらり")
	if err != nil || q2 != "きらり" {
		t.Fatalf("expected custom query 'きらり', got %q err=%v", q2, err)
	}
	resp2, err := dl.PollManualSearch(context.Background(), track.ID, searchID2)
	if err != nil {
		t.Fatal(err)
	}
	if len(resp2.Results) != 1 || !strings.Contains(resp2.Results[0].Filename, "arcod:777/") {
		t.Fatalf("expected 1 custom-query result for 'きらり', got %+v", resp2.Results)
	}

	// 3. Auto-download passes TrackNumber and DiscNumber into MatchQuery
	_ = q.EnqueueDownload(track.ID)
	items, _ := q.ListDownloads("pending")
	if err := dl.process(context.Background(), items[0]); err != nil {
		t.Fatal(err)
	}
	if len(rec.matchQueries) != 1 || rec.matchQueries[0].TrackNumber != 1 || rec.matchQueries[0].DiscNumber != 1 {
		t.Errorf("expected TrackNumber=1, DiscNumber=1 passed to FindBestTrackMatch, got %+v", rec.matchQueries)
	}
}

