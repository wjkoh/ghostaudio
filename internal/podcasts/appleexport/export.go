package appleexport

import (
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	_ "github.com/mattn/go-sqlite3"

	"github.com/wjkoh/ghostaudio/internal/store"
)

const appleCoreDataEpochUnix = 978307200 // 2001-01-01T00:00:00Z

// DefaultDBPath returns the standard macOS Apple Podcasts Core Data SQLite path.
func DefaultDBPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "Group Containers", "243LU875E5.groups.com.apple.podcasts", "Documents", "MTLibrary.sqlite")
}

// Show represents one podcast record extracted from Apple Podcasts ZMTPODCAST.
type Show struct {
	PK             int64  `json:"pk"`
	Title          string `json:"title"`
	Author         string `json:"author,omitempty"`
	FeedURL        string `json:"feed_url,omitempty"`
	WebpageURL     string `json:"webpage_url,omitempty"`
	Category       string `json:"category,omitempty"`
	StoreID        int64  `json:"store_id,omitempty"`
	Subscribed     *int64 `json:"subscribed,omitempty"`
	Hidden         *int64 `json:"hidden,omitempty"`
	EpisodesTotal  int    `json:"episodes_total"`
	EpisodesPlayed int    `json:"episodes_played"`
	AddedAt        string `json:"added_at,omitempty"`
	UpdatedAt      string `json:"updated_at,omitempty"`
	LastPlayedAt   string `json:"last_played_at,omitempty"`
}

// IsActive returns true when the show has a feed URL and is not marked
// unsubscribed or hidden in Apple Podcasts.
func (s Show) IsActive() bool {
	if strings.TrimSpace(s.FeedURL) == "" {
		return false
	}
	if s.Subscribed != nil && *s.Subscribed == 0 {
		return false
	}
	if s.Hidden != nil && *s.Hidden == 1 {
		return false
	}
	return true
}

// Episode represents one played or in-progress episode from ZMTEPISODE.
type Episode struct {
	GUID           string  `json:"guid"`
	FeedURL        string  `json:"feed_url,omitempty"`
	ShowTitle      string  `json:"show"`
	Title          string  `json:"title"`
	PlayheadSec    float64 `json:"playhead_sec"`
	DurationSec    float64 `json:"duration_sec"`
	PlayState      *int64  `json:"play_state,omitempty"`
	PlayCount      int     `json:"play_count,omitempty"`
	LastPlayedAt   string  `json:"last_played_at,omitempty"`
	LastPlayedUnix int64   `json:"last_played_unix,omitempty"`
	PublishedAt    string  `json:"published_at,omitempty"`
	AudioURL       string  `json:"audio_url,omitempty"`
}

// Station represents one custom Apple Podcasts station/playlist if present.
type Station struct {
	Title  string `json:"title"`
	Hidden *int64 `json:"hidden,omitempty"`
}

// SchemaInfo captures discovered Apple Podcasts SQLite tables and columns.
type SchemaInfo struct {
	Tables         []string `json:"tables"`
	PodcastColumns []string `json:"podcast_columns"`
	EpisodeColumns []string `json:"episode_columns"`
}

// Export contains the complete read-only snapshot from Apple Podcasts.
type Export struct {
	ExportedAt     string     `json:"exported_at"`
	DBPath         string     `json:"db_path"`
	Shows          []Show     `json:"shows"`
	RecentEpisodes []Episode  `json:"recent_episodes"`
	Stations       []Station  `json:"stations,omitempty"`
	Schema         SchemaInfo `json:"schema"`
}

// Read opens Apple Podcasts MTLibrary.sqlite strictly read-only, inspects the
// live schema dynamically (resilient across macOS versions), and extracts
// subscribed shows, recent playback history, and stations.
func Read(dbPath string, episodeLimit int) (*Export, error) {
	if dbPath == "" {
		dbPath = DefaultDBPath()
	}
	if episodeLimit <= 0 {
		episodeLimit = 200
	}
	if _, err := os.Stat(dbPath); err != nil {
		return nil, fmt.Errorf("open Apple Podcasts database %s: %w (run from a terminal with Full Disk Access)", dbPath, err)
	}

	dsn := fmt.Sprintf("file:%s?mode=ro&_busy_timeout=2000", encodeSQLiteURIPath(dbPath))
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, fmt.Errorf("open read-only sqlite %s: %w", dbPath, err)
	}
	defer db.Close()

	tables, err := listTables(db)
	if err != nil {
		return nil, fmt.Errorf("inspect Apple Podcasts database (ensure your terminal has Full Disk Access): %w", err)
	}
	tableSet := toSet(tables)
	if !tableSet["ZMTPODCAST"] {
		return nil, fmt.Errorf("database %s does not contain ZMTPODCAST table", dbPath)
	}

	pcols, err := tableColumns(db, "ZMTPODCAST")
	if err != nil {
		return nil, err
	}
	pSet := toSet(pcols)

	var ecols []string
	var eSet map[string]bool
	if tableSet["ZMTEPISODE"] {
		ecols, err = tableColumns(db, "ZMTEPISODE")
		if err != nil {
			return nil, err
		}
		eSet = toSet(ecols)
	} else {
		eSet = map[string]bool{}
	}

	counts := map[int64][2]int{}
	if tableSet["ZMTEPISODE"] && eSet["ZPODCAST"] {
		playedConds := make([]string, 0, 2)
		if eSet["ZLASTDATEPLAYED"] {
			playedConds = append(playedConds, "ZLASTDATEPLAYED IS NOT NULL")
		}
		if eSet["ZPLAYHEAD"] {
			playedConds = append(playedConds, "ZPLAYHEAD > 0")
		}
		playedExpr := "0"
		if len(playedConds) > 0 {
			playedExpr = "CASE WHEN " + strings.Join(playedConds, " OR ") + " THEN 1 ELSE 0 END"
		}
		q := fmt.Sprintf("SELECT ZPODCAST, COUNT(*), COALESCE(SUM(%s), 0) FROM ZMTEPISODE GROUP BY ZPODCAST", playedExpr)
		if rows, err := db.Query(q); err == nil {
			for rows.Next() {
				var pk sql.NullInt64
				var tot, played int
				if err := rows.Scan(&pk, &tot, &played); err == nil && pk.Valid {
					counts[pk.Int64] = [2]int{tot, played}
				}
			}
			_ = rows.Close()
		}
	}

	shows, err := readShows(db, pSet, counts)
	if err != nil {
		return nil, err
	}

	showByPK := make(map[int64]Show, len(shows))
	for _, s := range shows {
		showByPK[s.PK] = s
	}

	var episodes []Episode
	if tableSet["ZMTEPISODE"] {
		episodes, err = readEpisodes(db, eSet, showByPK, episodeLimit)
		if err != nil {
			return nil, err
		}
	}

	var stations []Station
	if tableSet["ZMTPLAYLIST"] {
		stations = readStations(db)
	}

	sort.Strings(tables)
	sort.Strings(pcols)
	sort.Strings(ecols)

	return &Export{
		ExportedAt:     time.Now().UTC().Format(time.RFC3339),
		DBPath:         dbPath,
		Shows:          shows,
		RecentEpisodes: episodes,
		Stations:       stations,
		Schema: SchemaInfo{
			Tables:         tables,
			PodcastColumns: pcols,
			EpisodeColumns: ecols,
		},
	}, nil
}

// WriteFiles persists chmod 600 JSON and portable OPML files for this export.
func (e *Export) WriteFiles(jsonPath, opmlPath string) (activeOPMLCount int, err error) {
	if err := os.MkdirAll(filepath.Dir(jsonPath), 0o700); err != nil {
		return 0, err
	}
	if err := os.MkdirAll(filepath.Dir(opmlPath), 0o700); err != nil {
		return 0, err
	}

	rawJSON, err := json.MarshalIndent(e, "", "  ")
	if err != nil {
		return 0, err
	}
	if err := os.WriteFile(jsonPath, append(rawJSON, '\n'), 0o600); err != nil {
		return 0, err
	}

	active := make([]Show, 0, len(e.Shows))
	for _, s := range e.Shows {
		if s.IsActive() {
			active = append(active, s)
		}
	}
	if len(active) == 0 {
		for _, s := range e.Shows {
			if strings.TrimSpace(s.FeedURL) != "" {
				active = append(active, s)
			}
		}
	}

	type opmlOutline struct {
		Type    string `xml:"type,attr"`
		Text    string `xml:"text,attr"`
		Title   string `xml:"title,attr"`
		XMLURL  string `xml:"xmlUrl,attr"`
		HTMLURL string `xml:"htmlUrl,attr,omitempty"`
	}
	type opmlHead struct {
		Title string `xml:"title"`
	}
	type opmlBody struct {
		Outlines []opmlOutline `xml:"outline"`
	}
	type opmlDoc struct {
		XMLName xml.Name `xml:"opml"`
		Version string   `xml:"version,attr"`
		Head    opmlHead `xml:"head"`
		Body    opmlBody `xml:"body"`
	}

	doc := opmlDoc{
		Version: "2.0",
		Head:    opmlHead{Title: "Apple Podcasts Subscriptions"},
	}
	for _, s := range active {
		doc.Body.Outlines = append(doc.Body.Outlines, opmlOutline{
			Type:    "rss",
			Text:    s.Title,
			Title:   s.Title,
			XMLURL:  s.FeedURL,
			HTMLURL: s.WebpageURL,
		})
	}
	rawXML, err := xml.MarshalIndent(doc, "", "  ")
	if err != nil {
		return 0, err
	}
	fullXML := append([]byte(xml.Header), append(rawXML, '\n')...)
	if err := os.WriteFile(opmlPath, fullXML, 0o600); err != nil {
		return 0, err
	}
	return len(active), nil
}

// ImportIntoStore imports active subscriptions and recent episode playback
// progress into GhostAudio's persistent SQLite store.
func (e *Export) ImportIntoStore(st *store.Store) (showsImported int, episodesImported int, err error) {
	if st == nil {
		return 0, 0, fmt.Errorf("store is nil")
	}
	for _, s := range e.Shows {
		if !s.IsActive() {
			continue
		}
		var storeURL string
		if s.StoreID > 0 {
			storeURL = fmt.Sprintf("https://podcasts.apple.com/podcast/id%d", s.StoreID)
		}
		if err := st.UpsertSubscription(store.Subscription{
			FeedURL:       s.FeedURL,
			Title:         s.Title,
			Author:        s.Author,
			Source:        "apple-export",
			AppleStoreURL: storeURL,
		}); err != nil {
			return showsImported, episodesImported, err
		}
		showsImported++
	}
	for _, ep := range e.RecentEpisodes {
		guid := strings.TrimSpace(ep.GUID)
		if guid == "" {
			guid = fmt.Sprintf("apple:%s:%s", ep.ShowTitle, ep.Title)
		}
		if err := st.UpsertEpisode(store.Episode{
			GUID:         guid,
			FeedURL:      ep.FeedURL,
			ShowTitle:    ep.ShowTitle,
			Title:        ep.Title,
			EnclosureURL: ep.AudioURL,
			DurationSec:  ep.DurationSec,
			PlayheadSec:  ep.PlayheadSec,
			PlayCount:    ep.PlayCount,
			LastPlayedAt: ep.LastPlayedUnix,
			Source:       "apple-export",
		}); err != nil {
			return showsImported, episodesImported, err
		}
		episodesImported++
	}
	return showsImported, episodesImported, nil
}

func readShows(db *sql.DB, cols map[string]bool, counts map[int64][2]int) ([]Show, error) {
	sel := []string{
		colOrNull(cols, "Z_PK"),
		colOrNull(cols, "ZTITLE"),
		colOrNull(cols, "ZAUTHOR"),
		firstColOrNull(cols, "ZFEEDURL", "ZUPDATEDFEEDURL"),
		colOrNull(cols, "ZWEBPAGEURL"),
		colOrNull(cols, "ZCATEGORY"),
		colOrNull(cols, "ZSTOREID"),
		colOrNull(cols, "ZSUBSCRIBED"),
		colOrNull(cols, "ZISHIDDEN"),
		castRealOrNull(cols, "ZADDEDDATE"),
		castRealOrNull(cols, "ZUPDATEDDATE"),
		castRealOrNull(cols, "ZLASTDATEPLAYED"),
	}
	order := "Z_PK"
	if cols["ZTITLE"] {
		order = "ZTITLE COLLATE NOCASE"
	}
	q := fmt.Sprintf("SELECT %s FROM ZMTPODCAST ORDER BY %s", strings.Join(sel, ", "), order)
	rows, err := db.Query(q)
	if err != nil {
		return nil, fmt.Errorf("query ZMTPODCAST: %w", err)
	}
	defer rows.Close()

	var shows []Show
	for rows.Next() {
		var pk, storeID, subscribed, hidden sql.NullInt64
		var title, author, feedURL, webpageURL, category sql.NullString
		var addedDate, updatedDate, lastPlayed any
		if err := rows.Scan(&pk, &title, &author, &feedURL, &webpageURL, &category,
			&storeID, &subscribed, &hidden, &addedDate, &updatedDate, &lastPlayed); err != nil {
			return nil, err
		}
		c := counts[pk.Int64]
		s := Show{
			PK:             pk.Int64,
			Title:          strings.TrimSpace(title.String),
			Author:         strings.TrimSpace(author.String),
			FeedURL:        strings.TrimSpace(feedURL.String),
			WebpageURL:     strings.TrimSpace(webpageURL.String),
			Category:       strings.TrimSpace(category.String),
			StoreID:        storeID.Int64,
			EpisodesTotal:  c[0],
			EpisodesPlayed: c[1],
			AddedAt:        formatAppleTimestampAny(addedDate),
			UpdatedAt:      formatAppleTimestampAny(updatedDate),
			LastPlayedAt:   formatAppleTimestampAny(lastPlayed),
		}
		if subscribed.Valid {
			v := subscribed.Int64
			s.Subscribed = &v
		}
		if hidden.Valid {
			v := hidden.Int64
			s.Hidden = &v
		}
		shows = append(shows, s)
	}
	return shows, rows.Err()
}

func readEpisodes(db *sql.DB, cols map[string]bool, showByPK map[int64]Show, limit int) ([]Episode, error) {
	sel := []string{
		colOrNull(cols, "ZPODCAST"),
		colOrNull(cols, "ZGUID"),
		colOrNull(cols, "ZTITLE"),
		colOrNull(cols, "ZCLEANEDTITLE"),
		castRealOrNull(cols, "ZPLAYHEAD"),
		castRealOrNull(cols, "ZDURATION"),
		colOrNull(cols, "ZPLAYSTATE"),
		colOrNull(cols, "ZPLAYCOUNT"),
		castRealOrNull(cols, "ZLASTDATEPLAYED"),
		castRealOrNull(cols, "ZPUBDATE"),
		firstColOrNull(cols, "ZENCLOSUREURL", "ZASSETURL", "ZWEBPAGEURL"),
	}
	var conds []string
	if cols["ZLASTDATEPLAYED"] {
		conds = append(conds, "ZLASTDATEPLAYED IS NOT NULL")
	}
	if cols["ZPLAYHEAD"] {
		conds = append(conds, "ZPLAYHEAD > 0")
	}
	where := "1=1"
	if len(conds) > 0 {
		where = strings.Join(conds, " OR ")
	}
	order := "Z_PK DESC"
	if cols["ZLASTDATEPLAYED"] {
		order = "ZLASTDATEPLAYED DESC"
	}

	q := fmt.Sprintf("SELECT %s FROM ZMTEPISODE WHERE %s ORDER BY %s LIMIT ?", strings.Join(sel, ", "), where, order)
	rows, err := db.Query(q, limit)
	if err != nil {
		return nil, fmt.Errorf("query ZMTEPISODE: %w", err)
	}
	defer rows.Close()

	var eps []Episode
	for rows.Next() {
		var podcastPK, playState, playCount sql.NullInt64
		var guid, title, cleanedTitle, audioURL sql.NullString
		var playhead, duration sql.NullFloat64
		var lastPlayed, pubDate any
		if err := rows.Scan(&podcastPK, &guid, &title, &cleanedTitle, &playhead, &duration,
			&playState, &playCount, &lastPlayed, &pubDate, &audioURL); err != nil {
			return nil, err
		}
		epTitle := strings.TrimSpace(title.String)
		if epTitle == "" {
			epTitle = strings.TrimSpace(cleanedTitle.String)
		}
		sh := showByPK[podcastPK.Int64]
		ep := Episode{
			GUID:           strings.TrimSpace(guid.String),
			FeedURL:        sh.FeedURL,
			ShowTitle:      sh.Title,
			Title:          epTitle,
			PlayheadSec:    playhead.Float64,
			DurationSec:    duration.Float64,
			PlayCount:      int(playCount.Int64),
			LastPlayedAt:   formatAppleTimestampAny(lastPlayed),
			LastPlayedUnix: appleTimestampUnixAny(lastPlayed),
			PublishedAt:    formatAppleTimestampAny(pubDate),
			AudioURL:       strings.TrimSpace(audioURL.String),
		}
		if playState.Valid {
			v := playState.Int64
			ep.PlayState = &v
		}
		eps = append(eps, ep)
	}
	return eps, rows.Err()
}

func readStations(db *sql.DB) []Station {
	cols, err := tableColumns(db, "ZMTPLAYLIST")
	if err != nil {
		return nil
	}
	cSet := toSet(cols)
	if !cSet["ZTITLE"] {
		return nil
	}
	q := fmt.Sprintf("SELECT ZTITLE, %s FROM ZMTPLAYLIST", colOrNull(cSet, "ZISHIDDEN"))
	rows, err := db.Query(q)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []Station
	for rows.Next() {
		var title sql.NullString
		var hidden sql.NullInt64
		if err := rows.Scan(&title, &hidden); err != nil {
			continue
		}
		t := strings.TrimSpace(title.String)
		if t == "" {
			continue
		}
		st := Station{Title: t}
		if hidden.Valid {
			v := hidden.Int64
			st.Hidden = &v
		}
		out = append(out, st)
	}
	return out
}

func listTables(db *sql.DB) ([]string, error) {
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type='table' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

func tableColumns(db *sql.DB, table string) ([]string, error) {
	rows, err := db.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

func toSet(xs []string) map[string]bool {
	m := make(map[string]bool, len(xs))
	for _, x := range xs {
		m[x] = true
	}
	return m
}

func colOrNull(cols map[string]bool, name string) string {
	if cols[name] {
		return name
	}
	return "NULL"
}

func castRealOrNull(cols map[string]bool, name string) string {
	if cols[name] {
		return fmt.Sprintf("CAST(%s AS REAL)", name)
	}
	return "NULL"
}

func firstColOrNull(cols map[string]bool, candidates ...string) string {
	for _, c := range candidates {
		if cols[c] {
			return c
		}
	}
	return "NULL"
}

func appleTimestampUnixAny(v any) int64 {
	switch val := v.(type) {
	case nil:
		return 0
	case float64:
		if val == 0 {
			return 0
		}
		return int64(val) + appleCoreDataEpochUnix
	case int64:
		if val == 0 {
			return 0
		}
		return val + appleCoreDataEpochUnix
	case time.Time:
		// go-sqlite3 parses TIMESTAMP columns assuming Unix epoch (1970); shift to Apple Core Data epoch (2001).
		if val.IsZero() {
			return 0
		}
		return val.Unix() + appleCoreDataEpochUnix
	default:
		return 0
	}
}

func formatAppleTimestampAny(v any) string {
	u := appleTimestampUnixAny(v)
	if u == 0 {
		return ""
	}
	return time.Unix(u, 0).UTC().Format(time.RFC3339)
}

func encodeSQLiteURIPath(p string) string {
	parts := strings.Split(p, "/")
	for i, seg := range parts {
		parts[i] = url.PathEscape(seg)
	}
	return strings.Join(parts, "/")
}
