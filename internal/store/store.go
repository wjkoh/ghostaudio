package store

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	_ "github.com/mattn/go-sqlite3"

	"github.com/wjkoh/ghostaudio/internal/api"
	"github.com/wjkoh/ghostaudio/internal/transcribe"
)

// Subscription describes one followed podcast RSS feed (local or synced from Apple Podcasts).
type Subscription struct {
	FeedURL       string `json:"feed_url"`
	Title         string `json:"title"`
	Author        string `json:"author,omitempty"`
	Source        string `json:"source"` // "local", "opml", or "apple"
	AppleStoreURL string `json:"apple_store_url,omitempty"`
	UpdatedAtUnix int64  `json:"updated_at_unix"`
}

// Episode represents one podcast episode with optional iOS playhead sync metadata.
type Episode struct {
	GUID          string  `json:"guid"`
	FeedURL       string  `json:"feed_url"`
	ShowTitle     string  `json:"show_title"`
	Title         string  `json:"title"`
	EnclosureURL  string  `json:"enclosure_url"`
	TranscriptURL string  `json:"transcript_url,omitempty"`
	MediaID       string  `json:"media_id,omitempty"`
	DurationSec   float64 `json:"duration_sec"`
	PlayheadSec   float64 `json:"playhead_sec"`
	PlayCount     int     `json:"play_count"`
	LastPlayedAt  int64   `json:"last_played_unix"`
	Source        string  `json:"source"`
}

// TranscriptMatch represents one ranked bilingual FTS5 search hit.
type TranscriptMatch struct {
	MediaID  string  `json:"media_id"`
	StartSec float64 `json:"start_sec"`
	EndSec   float64 `json:"end_sec"`
	Speaker  string  `json:"speaker,omitempty"`
	Text     string  `json:"text"`
}

// InboxRequest represents a recommended podcast or episode staged for TUI review.
type InboxRequest struct {
	ID        int64  `json:"id"`
	Kind      string `json:"kind"` // "subscribe" or "play"
	Title     string `json:"title"`
	URL       string `json:"url"`
	Note      string `json:"note,omitempty"`
	Status    string `json:"status"` // "pending", "approved", "dismissed"
	CreatedAt int64  `json:"created_at_unix"`
}

// Store persists catalog metadata, bookmarks, podcast sync state, bilingual FTS5
// transcripts, and daily Gemini transcription usage in WAL-mode SQLite.
type Store struct {
	db *sql.DB
}

// Open initializes or migrates the SQLite WAL database at dbPath.
func Open(dbPath string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		return nil, fmt.Errorf("create db dir: %w", err)
	}
	dsn := fmt.Sprintf("file:%s?_journal_mode=WAL&_busy_timeout=5000&_foreign_keys=ON", dbPath)
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", dbPath, err)
	}
	db.SetMaxOpenConns(1) // Serialize writers cleanly under SQLite WAL.
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the underlying SQLite connection.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *Store) migrate() error {
	const schema = `
CREATE TABLE IF NOT EXISTS media_items (
	id TEXT PRIMARY KEY,
	source_type TEXT NOT NULL,
	path TEXT NOT NULL UNIQUE,
	title TEXT NOT NULL,
	artist TEXT NOT NULL DEFAULT '',
	album TEXT NOT NULL DEFAULT '',
	codec TEXT NOT NULL DEFAULT '',
	sample_rate_hz INTEGER NOT NULL DEFAULT 0,
	bit_depth INTEGER NOT NULL DEFAULT 0,
	channels INTEGER NOT NULL DEFAULT 0,
	duration_sec REAL NOT NULL DEFAULT 0,
	file_size_bytes INTEGER NOT NULL DEFAULT 0,
	sonos_compatible INTEGER NOT NULL DEFAULT 0,
	transcript_status TEXT NOT NULL DEFAULT 'none',
	updated_at INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS chapters (
	media_id TEXT NOT NULL,
	chapter_index INTEGER NOT NULL,
	title TEXT NOT NULL,
	start_sec REAL NOT NULL,
	end_sec REAL NOT NULL,
	PRIMARY KEY (media_id, chapter_index)
);

CREATE TABLE IF NOT EXISTS bookmarks (
	media_id TEXT PRIMARY KEY,
	position_sec REAL NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS subscriptions (
	feed_url TEXT PRIMARY KEY,
	title TEXT NOT NULL,
	author TEXT NOT NULL DEFAULT '',
	source TEXT NOT NULL DEFAULT 'local',
	apple_store_url TEXT NOT NULL DEFAULT '',
	updated_at INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS episodes (
	guid TEXT PRIMARY KEY,
	feed_url TEXT NOT NULL DEFAULT '',
	show_title TEXT NOT NULL DEFAULT '',
	title TEXT NOT NULL,
	enclosure_url TEXT NOT NULL DEFAULT '',
	transcript_url TEXT NOT NULL DEFAULT '',
	media_id TEXT NOT NULL DEFAULT '',
	duration_sec REAL NOT NULL DEFAULT 0,
	playhead_sec REAL NOT NULL DEFAULT 0,
	play_count INTEGER NOT NULL DEFAULT 0,
	last_played_unix INTEGER NOT NULL DEFAULT 0,
	source TEXT NOT NULL DEFAULT 'rss'
);

CREATE INDEX IF NOT EXISTS idx_episodes_last_played ON episodes(last_played_unix DESC);

CREATE TABLE IF NOT EXISTS transcript_segments (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	media_id TEXT NOT NULL,
	start_sec REAL NOT NULL,
	end_sec REAL NOT NULL,
	speaker TEXT NOT NULL DEFAULT '',
	text TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_segments_media_time ON transcript_segments(media_id, start_sec);

CREATE VIRTUAL TABLE IF NOT EXISTS transcript_fts_en USING fts5(
	media_id UNINDEXED,
	seg_id UNINDEXED,
	text,
	tokenize='porter unicode61'
);

CREATE VIRTUAL TABLE IF NOT EXISTS transcript_fts_trigram USING fts5(
	media_id UNINDEXED,
	seg_id UNINDEXED,
	text,
	tokenize='trigram'
);

CREATE TABLE IF NOT EXISTS transcribe_usage (
	day_utc TEXT PRIMARY KEY,
	minutes_used REAL NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS inbox_requests (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	kind TEXT NOT NULL,
	title TEXT NOT NULL,
	url TEXT NOT NULL,
	note TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'pending',
	created_at INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS zone_queues (
	zone_id TEXT NOT NULL,
	position INTEGER NOT NULL,
	media_id TEXT NOT NULL DEFAULT '',
	path TEXT NOT NULL DEFAULT '',
	title TEXT NOT NULL DEFAULT '',
	artist TEXT NOT NULL DEFAULT '',
	start_sec REAL NOT NULL DEFAULT 0,
	repeat_count INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (zone_id, position)
);

CREATE TABLE IF NOT EXISTS zone_queue_settings (
	zone_id TEXT PRIMARY KEY,
	repeat_queue INTEGER NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL DEFAULT 0
);
`
	if _, err := s.db.Exec(schema); err != nil {
		return fmt.Errorf("apply sqlite schema: %w", err)
	}
	return nil
}

// SaveBookmark records the latest playback position for mediaID.
func (s *Store) SaveBookmark(mediaID string, posSec float64) error {
	_, err := s.db.Exec(`
		INSERT INTO bookmarks(media_id, position_sec, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(media_id) DO UPDATE SET position_sec=excluded.position_sec, updated_at=excluded.updated_at
	`, mediaID, posSec, time.Now().Unix())
	return err
}

// GetBookmark retrieves the saved resume offset in seconds.
func (s *Store) GetBookmark(mediaID string) (float64, bool, error) {
	var pos float64
	err := s.db.QueryRow(`SELECT position_sec FROM bookmarks WHERE media_id = ?`, mediaID).Scan(&pos)
	if err == sql.ErrNoRows {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return pos, true, nil
}

// ReplaceZoneQueue persists the ordered pending queue for zoneID atomically.
func (s *Store) ReplaceZoneQueue(zoneID string, items []api.QueueItem) error {
	zoneID = strings.TrimSpace(zoneID)
	if zoneID == "" {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`DELETE FROM zone_queues WHERE zone_id = ?`, zoneID); err != nil {
		return err
	}
	for i, it := range items {
		if _, err := tx.Exec(`
			INSERT INTO zone_queues(zone_id, position, media_id, path, title, artist, start_sec, repeat_count)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		`, zoneID, i, it.MediaID, it.Path, it.Title, it.Artist, it.StartSec, it.Repeat); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// LoadAllZoneQueues restores all persisted zone playback queues in order.
func (s *Store) LoadAllZoneQueues() (map[string][]api.QueueItem, error) {
	rows, err := s.db.Query(`
		SELECT zone_id, media_id, path, title, artist, start_sec, repeat_count
		FROM zone_queues
		ORDER BY zone_id ASC, position ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string][]api.QueueItem)
	for rows.Next() {
		var zoneID string
		var it api.QueueItem
		if err := rows.Scan(&zoneID, &it.MediaID, &it.Path, &it.Title, &it.Artist, &it.StartSec, &it.Repeat); err != nil {
			return nil, err
		}
		out[zoneID] = append(out[zoneID], it)
	}
	return out, rows.Err()
}

// SetZoneRepeatQueue persists whether zoneID cycles finished tracks to the tail of its queue.
func (s *Store) SetZoneRepeatQueue(zoneID string, enabled bool) error {
	zoneID = strings.TrimSpace(zoneID)
	if zoneID == "" {
		return nil
	}
	val := 0
	if enabled {
		val = 1
	}
	_, err := s.db.Exec(`
		INSERT INTO zone_queue_settings(zone_id, repeat_queue, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(zone_id) DO UPDATE SET repeat_queue=excluded.repeat_queue, updated_at=excluded.updated_at
	`, zoneID, val, time.Now().Unix())
	return err
}

// LoadAllZoneRepeatQueue restores persisted repeat_queue flags per zone.
func (s *Store) LoadAllZoneRepeatQueue() (map[string]bool, error) {
	rows, err := s.db.Query(`SELECT zone_id, repeat_queue FROM zone_queue_settings WHERE repeat_queue != 0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]bool)
	for rows.Next() {
		var zoneID string
		var flag int
		if err := rows.Scan(&zoneID, &flag); err != nil {
			return nil, err
		}
		if flag != 0 {
			out[zoneID] = true
		}
	}
	return out, rows.Err()
}

// UpsertMedia persists a catalog MediaItem and its chapters.
func (s *Store) UpsertMedia(item api.MediaItem) error {
	sonosInt := 0
	if item.SonosCompatible {
		sonosInt = 1
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	_, err = tx.Exec(`
		INSERT INTO media_items(id, source_type, path, title, artist, album, codec, sample_rate_hz, bit_depth, channels, duration_sec, file_size_bytes, sonos_compatible, transcript_status, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			source_type=excluded.source_type,
			path=excluded.path,
			title=excluded.title,
			artist=excluded.artist,
			album=excluded.album,
			codec=excluded.codec,
			sample_rate_hz=excluded.sample_rate_hz,
			bit_depth=excluded.bit_depth,
			channels=excluded.channels,
			duration_sec=excluded.duration_sec,
			file_size_bytes=excluded.file_size_bytes,
			sonos_compatible=excluded.sonos_compatible,
			updated_at=excluded.updated_at
	`, item.ID, item.SourceType, item.Path, item.Title, item.Artist, item.Album, item.Codec,
		item.SampleRateHz, item.BitDepth, item.Channels, item.DurationSec, item.FileSizeBytes,
		sonosInt, item.TranscriptStatus, time.Now().Unix())
	if err != nil {
		return err
	}

	if len(item.Chapters) > 0 {
		if _, err := tx.Exec(`DELETE FROM chapters WHERE media_id = ?`, item.ID); err != nil {
			return err
		}
		for _, ch := range item.Chapters {
			if _, err := tx.Exec(`INSERT INTO chapters(media_id, chapter_index, title, start_sec, end_sec) VALUES (?, ?, ?, ?, ?)`,
				item.ID, ch.Index, ch.Title, ch.StartSec, ch.EndSec); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// UpsertSubscription inserts or updates one podcast subscription.
func (s *Store) UpsertSubscription(sub Subscription) error {
	if sub.UpdatedAtUnix == 0 {
		sub.UpdatedAtUnix = time.Now().Unix()
	}
	_, err := s.db.Exec(`
		INSERT INTO subscriptions(feed_url, title, author, source, apple_store_url, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(feed_url) DO UPDATE SET
			title=CASE WHEN excluded.title != '' THEN excluded.title ELSE subscriptions.title END,
			author=CASE WHEN excluded.author != '' THEN excluded.author ELSE subscriptions.author END,
			apple_store_url=CASE WHEN excluded.apple_store_url != '' THEN excluded.apple_store_url ELSE subscriptions.apple_store_url END,
			updated_at=excluded.updated_at
	`, sub.FeedURL, sub.Title, sub.Author, sub.Source, sub.AppleStoreURL, sub.UpdatedAtUnix)
	return err
}

// ListSubscriptions returns all followed RSS feeds sorted by title.
func (s *Store) ListSubscriptions() ([]Subscription, error) {
	rows, err := s.db.Query(`SELECT feed_url, title, author, source, apple_store_url, updated_at FROM subscriptions ORDER BY LOWER(title)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Subscription
	for rows.Next() {
		var sub Subscription
		if err := rows.Scan(&sub.FeedURL, &sub.Title, &sub.Author, &sub.Source, &sub.AppleStoreURL, &sub.UpdatedAtUnix); err != nil {
			return nil, err
		}
		out = append(out, sub)
	}
	return out, rows.Err()
}

// UpsertEpisode inserts or updates one podcast episode record.
func (s *Store) UpsertEpisode(ep Episode) error {
	_, err := s.db.Exec(`
		INSERT INTO episodes(guid, feed_url, show_title, title, enclosure_url, transcript_url, media_id, duration_sec, playhead_sec, play_count, last_played_unix, source)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(guid) DO UPDATE SET
			show_title=CASE WHEN excluded.show_title != '' THEN excluded.show_title ELSE episodes.show_title END,
			title=CASE WHEN excluded.title != '' THEN excluded.title ELSE episodes.title END,
			enclosure_url=CASE WHEN excluded.enclosure_url != '' THEN excluded.enclosure_url ELSE episodes.enclosure_url END,
			transcript_url=CASE WHEN excluded.transcript_url != '' THEN excluded.transcript_url ELSE episodes.transcript_url END,
			media_id=CASE WHEN excluded.media_id != '' THEN excluded.media_id ELSE episodes.media_id END,
			duration_sec=CASE WHEN excluded.duration_sec > 0 THEN excluded.duration_sec ELSE episodes.duration_sec END,
			playhead_sec=CASE WHEN excluded.last_played_unix >= episodes.last_played_unix THEN excluded.playhead_sec ELSE episodes.playhead_sec END,
			play_count=MAX(episodes.play_count, excluded.play_count),
			last_played_unix=MAX(episodes.last_played_unix, excluded.last_played_unix)
	`, ep.GUID, ep.FeedURL, ep.ShowTitle, ep.Title, ep.EnclosureURL, ep.TranscriptURL,
		ep.MediaID, ep.DurationSec, ep.PlayheadSec, ep.PlayCount, ep.LastPlayedAt, ep.Source)
	return err
}

// RecentEpisodes returns the most recently played or in-progress podcast episodes.
func (s *Store) RecentEpisodes(limit int) ([]Episode, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.Query(`
		SELECT guid, feed_url, show_title, title, enclosure_url, transcript_url, media_id,
		       duration_sec, playhead_sec, play_count, last_played_unix, source
		FROM episodes
		WHERE last_played_unix > 0 OR playhead_sec > 0
		ORDER BY last_played_unix DESC, playhead_sec DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Episode
	for rows.Next() {
		var ep Episode
		if err := rows.Scan(&ep.GUID, &ep.FeedURL, &ep.ShowTitle, &ep.Title, &ep.EnclosureURL,
			&ep.TranscriptURL, &ep.MediaID, &ep.DurationSec, &ep.PlayheadSec, &ep.PlayCount,
			&ep.LastPlayedAt, &ep.Source); err != nil {
			return nil, err
		}
		out = append(out, ep)
	}
	return out, rows.Err()
}

// ReplaceTranscriptSegments atomically replaces all transcript segments for
// mediaID and rebuilds both English unicode61 and CJK/Korean trigram FTS5 indexes.
func (s *Store) ReplaceTranscriptSegments(mediaID, source string, segments []transcribe.Segment) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`DELETE FROM transcript_fts_en WHERE media_id = ?`, mediaID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM transcript_fts_trigram WHERE media_id = ?`, mediaID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM transcript_segments WHERE media_id = ?`, mediaID); err != nil {
		return err
	}

	stmtSeg, err := tx.Prepare(`INSERT INTO transcript_segments(media_id, start_sec, end_sec, speaker, text) VALUES (?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmtSeg.Close()
	stmtEn, err := tx.Prepare(`INSERT INTO transcript_fts_en(media_id, seg_id, text) VALUES (?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmtEn.Close()
	stmtTri, err := tx.Prepare(`INSERT INTO transcript_fts_trigram(media_id, seg_id, text) VALUES (?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmtTri.Close()

	for _, seg := range segments {
		text := strings.TrimSpace(seg.Text)
		if text == "" {
			continue
		}
		res, err := stmtSeg.Exec(mediaID, seg.StartSec, seg.EndSec, seg.Speaker, text)
		if err != nil {
			return err
		}
		segID, err := res.LastInsertId()
		if err != nil {
			return err
		}
		if _, err := stmtEn.Exec(mediaID, segID, text); err != nil {
			return err
		}
		if _, err := stmtTri.Exec(mediaID, segID, text); err != nil {
			return err
		}
	}

	_, _ = tx.Exec(`UPDATE media_items SET transcript_status = ? WHERE id = ?`, source, mediaID)
	return tx.Commit()
}

const (
	maxFTSQueryRunes  = 512
	maxFTSQueryTokens = 24
)

func formatFTSToken(tok string) (formatted string, substantial bool) {
	runes := []rune(tok)
	if len(runes) == 0 {
		return "", false
	}
	if len(runes) == 1 && runes[0] < 128 {
		return `"` + tok + `"`, false
	}
	return `"` + tok + `"*`, true
}

// sanitizeFTSQuery strips FTS5 operators and punctuation, splits Unicode
// letters and numbers, and emits prefix-wildcard tokens ("tok"*) so both
// English terms and multi-word Korean stems with particles match via BM25.
func sanitizeFTSQuery(raw string) string {
	runes := []rune(raw)
	if len(runes) > maxFTSQueryRunes {
		runes = runes[:maxFTSQueryRunes]
	}
	var tokens []string
	hasSubstantial := false
	var cur strings.Builder
	for _, r := range runes {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			cur.WriteRune(r)
		} else if cur.Len() > 0 {
			tok, sub := formatFTSToken(cur.String())
			if sub {
				hasSubstantial = true
			}
			tokens = append(tokens, tok)
			cur.Reset()
			if len(tokens) >= maxFTSQueryTokens {
				break
			}
		}
	}
	if cur.Len() > 0 && len(tokens) < maxFTSQueryTokens {
		tok, sub := formatFTSToken(cur.String())
		if sub {
			hasSubstantial = true
		}
		tokens = append(tokens, tok)
	}
	if !hasSubstantial {
		return ""
	}
	return strings.Join(tokens, " ")
}

// SearchTranscripts queries porter unicode61 with prefix-wildcard tokens first
// (handling English and multi-word Korean stem+particle queries via BM25),
// falls back to trigram FTS5 for mid-word Korean compound nouns, and uses LIKE
// as a final safety net for ultra-short mid-word substrings.
func (s *Store) SearchTranscripts(query, mediaID string, limit int) ([]TranscriptMatch, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 20
	}

	// 1. Prefix-wildcard FTS5 on porter unicode61 (fast BM25 for English and Korean stems).
	if ftsQuery := sanitizeFTSQuery(q); ftsQuery != "" {
		if hits, err := s.queryFTSTable("transcript_fts_en", ftsQuery, mediaID, limit); err == nil && len(hits) > 0 {
			return hits, nil
		}
	}

	// 2. Trigram FTS5 for mid-word compound nouns (e.g. "낭독회" inside "심야낭독회").
	if len([]rune(q)) >= 3 {
		escaped := `"` + strings.ReplaceAll(q, `"`, `""`) + `"`
		if hits, err := s.queryFTSTable("transcript_fts_trigram", escaped, mediaID, limit); err == nil && len(hits) > 0 {
			return hits, nil
		}
	}

	// 3. Substring LIKE safety net for short (<3 rune) mid-word queries.
	return s.searchTranscriptsLike(q, mediaID, limit)
}

func (s *Store) queryFTSTable(ftsTable, matchExpr, mediaID string, limit int) ([]TranscriptMatch, error) {
	var rows *sql.Rows
	var err error
	if mediaID != "" {
		rows, err = s.db.Query(fmt.Sprintf(`
			SELECT s.media_id, s.start_sec, s.end_sec, s.speaker, s.text
			FROM %s f
			JOIN transcript_segments s ON s.id = f.seg_id
			WHERE f.text MATCH ? AND f.media_id = ?
			ORDER BY bm25(%s)
			LIMIT ?
		`, ftsTable, ftsTable), matchExpr, mediaID, limit)
	} else {
		rows, err = s.db.Query(fmt.Sprintf(`
			SELECT s.media_id, s.start_sec, s.end_sec, s.speaker, s.text
			FROM %s f
			JOIN transcript_segments s ON s.id = f.seg_id
			WHERE f.text MATCH ?
			ORDER BY bm25(%s)
			LIMIT ?
		`, ftsTable, ftsTable), matchExpr, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMatches(rows)
}

func (s *Store) searchTranscriptsLike(q, mediaID string, limit int) ([]TranscriptMatch, error) {
	pattern := "%" + q + "%"
	var rows *sql.Rows
	var err error
	if mediaID != "" {
		rows, err = s.db.Query(`
			SELECT media_id, start_sec, end_sec, speaker, text
			FROM transcript_segments
			WHERE media_id = ? AND text LIKE ?
			ORDER BY start_sec ASC
			LIMIT ?
		`, mediaID, pattern, limit)
	} else {
		rows, err = s.db.Query(`
			SELECT media_id, start_sec, end_sec, speaker, text
			FROM transcript_segments
			WHERE text LIKE ?
			ORDER BY start_sec ASC
			LIMIT ?
		`, pattern, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMatches(rows)
}

func scanMatches(rows *sql.Rows) ([]TranscriptMatch, error) {
	var out []TranscriptMatch
	for rows.Next() {
		var m TranscriptMatch
		if err := rows.Scan(&m.MediaID, &m.StartSec, &m.EndSec, &m.Speaker, &m.Text); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// TranscriptWindow returns all transcript segments overlapping [centerSec-windowSec, centerSec+windowSec].
func (s *Store) TranscriptWindow(mediaID string, centerSec, windowSec float64) ([]transcribe.Segment, error) {
	if windowSec <= 0 {
		windowSec = 60
	}
	lo := centerSec - windowSec
	if lo < 0 {
		lo = 0
	}
	hi := centerSec + windowSec
	rows, err := s.db.Query(`
		SELECT start_sec, end_sec, speaker, text
		FROM transcript_segments
		WHERE media_id = ? AND end_sec >= ? AND start_sec <= ?
		ORDER BY start_sec ASC
	`, mediaID, lo, hi)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []transcribe.Segment
	for rows.Next() {
		var seg transcribe.Segment
		if err := rows.Scan(&seg.StartSec, &seg.EndSec, &seg.Speaker, &seg.Text); err != nil {
			return nil, err
		}
		out = append(out, seg)
	}
	return out, rows.Err()
}

// TranscriptStatuses returns a map of media_id -> transcript_status for all
// persisted media items that already have transcripts indexed.
func (s *Store) TranscriptStatuses() (map[string]string, error) {
	rows, err := s.db.Query(`SELECT id, transcript_status FROM media_items WHERE transcript_status != '' AND transcript_status != 'none'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]string)
	for rows.Next() {
		var id, st string
		if err := rows.Scan(&id, &st); err != nil {
			return nil, err
		}
		out[id] = st
	}
	return out, rows.Err()
}

// DailyTranscribedMinutes returns how many audio minutes have been sent to
// cloud transcription on dayUTC (YYYY-MM-DD).
func (s *Store) DailyTranscribedMinutes(dayUTC string) (float64, error) {
	var mins float64
	err := s.db.QueryRow(`SELECT minutes_used FROM transcribe_usage WHERE day_utc = ?`, dayUTC).Scan(&mins)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return mins, err
}

// RecordTranscribedMinutes increments daily cloud transcription usage.
func (s *Store) RecordTranscribedMinutes(dayUTC string, deltaMins float64) error {
	_, err := s.db.Exec(`
		INSERT INTO transcribe_usage(day_utc, minutes_used)
		VALUES (?, ?)
		ON CONFLICT(day_utc) DO UPDATE SET minutes_used = transcribe_usage.minutes_used + excluded.minutes_used
	`, dayUTC, deltaMins)
	return err
}

// AddInboxRequest stages a proposed podcast subscription or episode in the TUI inbox.
func (s *Store) AddInboxRequest(kind, title, reqURL, note string) (int64, error) {
	res, err := s.db.Exec(`
		INSERT INTO inbox_requests(kind, title, url, note, status, created_at)
		VALUES (?, ?, ?, ?, 'pending', ?)
	`, kind, title, reqURL, note, time.Now().Unix())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ListInboxRequests lists staged inbox requests ordered newest first.
func (s *Store) ListInboxRequests(status string) ([]InboxRequest, error) {
	var rows *sql.Rows
	var err error
	if status != "" {
		rows, err = s.db.Query(`SELECT id, kind, title, url, note, status, created_at FROM inbox_requests WHERE status = ? ORDER BY id DESC`, status)
	} else {
		rows, err = s.db.Query(`SELECT id, kind, title, url, note, status, created_at FROM inbox_requests ORDER BY id DESC`)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InboxRequest
	for rows.Next() {
		var r InboxRequest
		if err := rows.Scan(&r.ID, &r.Kind, &r.Title, &r.URL, &r.Note, &r.Status, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
