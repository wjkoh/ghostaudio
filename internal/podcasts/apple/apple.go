package apple

import (
	"database/sql"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "github.com/mattn/go-sqlite3"

	"github.com/wjkoh/ghostaudio/internal/store"
	"github.com/wjkoh/ghostaudio/internal/transcribe"
)

// CoreDataEpochOffset converts Apple Core Data CFAbsoluteTime (2001-01-01 UTC)
// to standard Unix epoch seconds (1970-01-01 UTC).
const CoreDataEpochOffset = 978307200

// DefaultDBPath returns the standard macOS Apple Podcasts Core Data SQLite path.
func DefaultDBPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "Group Containers", "243LU875E5.groups.com.apple.podcasts", "Documents", "MTLibrary.sqlite")
}

// DefaultTTMLCacheDir returns Apple Podcasts local cached TTML transcript root.
func DefaultTTMLCacheDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "Group Containers", "243LU875E5.groups.com.apple.podcasts", "Library", "Cache", "Assets", "TTML")
}

// CoreDataToUnix converts an Apple Core Data timestamp to Unix seconds.
func CoreDataToUnix(cd float64) int64 {
	if cd <= 0 {
		return 0
	}
	return int64(cd) + CoreDataEpochOffset
}

// Snapshot holds read-only subscriptions and recently played episodes read from
// a verified temporary copy of MTLibrary.sqlite.
type Snapshot struct {
	Subscriptions []store.Subscription
	Episodes      []store.Episode
}

// ReadSnapshot copies MTLibrary.sqlite (+ optional -wal and -shm) into an
// ephemeral directory, verifies PRAGMA quick_check with up to 3 retries, and
// reads followed feeds and played episodes strictly read-only.
func ReadSnapshot(dbPath string) (Snapshot, error) {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(200 * time.Millisecond)
		}
		snap, err := readSnapshotOnce(dbPath)
		if err == nil {
			return snap, nil
		}
		lastErr = err
	}
	return Snapshot{}, lastErr
}

func readSnapshotOnce(dbPath string) (Snapshot, error) {
	tmpDir, err := os.MkdirTemp("", "ghostaudio-apple-snap-*")
	if err != nil {
		return Snapshot{}, err
	}
	defer os.RemoveAll(tmpDir)

	dstDB := filepath.Join(tmpDir, "MTLibrary.sqlite")
	if err := copyFile(dbPath, dstDB); err != nil {
		return Snapshot{}, err
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		_ = copyFile(dbPath+suffix, dstDB+suffix)
	}

	dsn := fmt.Sprintf("file:%s?mode=ro&_busy_timeout=2000", dstDB)
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return Snapshot{}, err
	}
	defer db.Close()

	var check string
	if err := db.QueryRow(`PRAGMA quick_check`).Scan(&check); err != nil || strings.ToLower(check) != "ok" {
		return Snapshot{}, fmt.Errorf("snapshot quick_check failed: %q (%w)", check, err)
	}

	var snap Snapshot

	// 1. Read followed podcasts from ZMTPODCAST.
	subRows, err := db.Query(`
		SELECT COALESCE(ZTITLE, ''), COALESCE(ZAUTHOR, ''), COALESCE(ZFEEDURL, '')
		FROM ZMTPODCAST
		WHERE COALESCE(ZFEEDURL, '') != ''
	`)
	if err != nil {
		return Snapshot{}, fmt.Errorf("query ZMTPODCAST: %w", err)
	}
	for subRows.Next() {
		var title, author, feedURL string
		if err := subRows.Scan(&title, &author, &feedURL); err != nil {
			_ = subRows.Close()
			return Snapshot{}, err
		}
		snap.Subscriptions = append(snap.Subscriptions, store.Subscription{
			FeedURL: feedURL,
			Title:   title,
			Author:  author,
			Source:  "apple",
		})
	}
	_ = subRows.Close()

	// 2. Inspect ZMTEPISODE columns dynamically across macOS versions (14, 15, 26+)
	// because Apple renames enclosure URL columns (e.g. ZENCLOSUREURL -> ZASSETURL).
	epCols := tableColumns(db, "ZMTEPISODE")
	pickCol := func(candidates ...string) string {
		for _, c := range candidates {
			if epCols[c] {
				return "COALESCE(e." + c + ", '')"
			}
		}
		return "''"
	}
	pickNumCol := func(candidates ...string) string {
		for _, c := range candidates {
			if epCols[c] {
				return "COALESCE(e." + c + ", 0)"
			}
		}
		return "0"
	}

	uuidExpr := pickCol("ZUUID", "ZGUID")
	if uuidExpr == "''" {
		uuidExpr = "CAST(e.Z_PK AS TEXT)"
	}
	enclosureExpr := pickCol("ZENCLOSUREURL", "ZASSETURL", "ZWEBPAGEURL")
	durExpr := pickNumCol("ZDURATION")
	playheadExpr := pickNumCol("ZPLAYHEAD")
	playCountExpr := pickNumCol("ZPLAYCOUNT")
	lastPlayedExpr := pickNumCol("ZLASTDATEPLAYED")

	epQuery := fmt.Sprintf(`
		SELECT
			%s,
			COALESCE(p.ZFEEDURL, ''),
			COALESCE(p.ZTITLE, ''),
			COALESCE(e.ZTITLE, ''),
			%s,
			%s,
			%s,
			%s,
			%s
		FROM ZMTEPISODE e
		LEFT JOIN ZMTPODCAST p ON e.ZPODCAST = p.Z_PK
		WHERE %s > 0 OR %s > 0
		ORDER BY %s DESC
		LIMIT 200
	`, uuidExpr, enclosureExpr, durExpr, playheadExpr, playCountExpr, lastPlayedExpr, lastPlayedExpr, playheadExpr, lastPlayedExpr)

	epRows, err := db.Query(epQuery)
	if err != nil {
		return Snapshot{}, fmt.Errorf("query ZMTEPISODE: %w", err)
	}
	for epRows.Next() {
		var ep store.Episode
		var lastPlayedCD float64
		if err := epRows.Scan(&ep.GUID, &ep.FeedURL, &ep.ShowTitle, &ep.Title,
			&ep.EnclosureURL, &ep.DurationSec, &ep.PlayheadSec, &ep.PlayCount, &lastPlayedCD); err != nil {
			_ = epRows.Close()
			return Snapshot{}, err
		}
		ep.LastPlayedAt = CoreDataToUnix(lastPlayedCD)
		ep.Source = "apple"
		snap.Episodes = append(snap.Episodes, ep)
	}
	_ = epRows.Close()
	return snap, nil
}

func tableColumns(db *sql.DB, table string) map[string]bool {
	cols := make(map[string]bool)
	rows, err := db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return cols
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err == nil {
			cols[strings.ToUpper(name)] = true
		}
	}
	return cols
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	closeErr := out.Close()
	if err != nil {
		return err
	}
	return closeErr
}

// ParseTTML parses Apple Podcasts TTML XML transcripts (<p begin="..." end="...">)
// into timestamped Segments ready for SQLite FTS5 indexing.
func ParseTTML(r io.Reader) ([]transcribe.Segment, error) {
	dec := xml.NewDecoder(r)
	var out []transcribe.Segment
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("decode TTML: %w", err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok || se.Name.Local != "p" {
			continue
		}
		var beginStr, endStr, speaker string
		for _, a := range se.Attr {
			switch a.Name.Local {
			case "begin":
				beginStr = a.Value
			case "end":
				endStr = a.Value
			case "agent":
				speaker = a.Value
			}
		}
		text, err := collectText(dec, se.Name.Local)
		if err != nil {
			return nil, err
		}
		text = strings.Join(strings.Fields(text), " ")
		if text == "" {
			continue
		}
		out = append(out, transcribe.Segment{
			StartSec: ParseTTMLTime(beginStr),
			EndSec:   ParseTTMLTime(endStr),
			Speaker:  speaker,
			Text:     text,
		})
	}
	return out, nil
}

func collectText(dec *xml.Decoder, endTag string) (string, error) {
	var b strings.Builder
	depth := 1
	for depth > 0 {
		tok, err := dec.Token()
		if err != nil {
			return "", err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
		case xml.EndElement:
			depth--
			if depth == 0 && t.Name.Local == endTag {
				return b.String(), nil
			}
			b.WriteByte(' ')
		case xml.CharData:
			b.Write(t)
		}
	}
	return b.String(), nil
}

// ParseTTMLTime parses TTML timestamps ("00:01:23.450", "01:23.45", or "83.45s").
func ParseTTMLTime(raw string) float64 {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	if strings.HasSuffix(s, "s") {
		v, _ := strconv.ParseFloat(strings.TrimSuffix(s, "s"), 64)
		return v
	}
	parts := strings.Split(s, ":")
	switch len(parts) {
	case 2:
		m, _ := strconv.ParseFloat(parts[0], 64)
		sec, _ := strconv.ParseFloat(parts[1], 64)
		return m*60 + sec
	case 3:
		h, _ := strconv.ParseFloat(parts[0], 64)
		m, _ := strconv.ParseFloat(parts[1], 64)
		sec, _ := strconv.ParseFloat(parts[2], 64)
		return h*3600 + m*60 + sec
	default:
		v, _ := strconv.ParseFloat(s, 64)
		return v
	}
}
