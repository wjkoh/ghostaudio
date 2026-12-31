package appleexport

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"

	"github.com/wjkoh/ghostaudio/internal/podcasts/opml"
	"github.com/wjkoh/ghostaudio/internal/store"
)

func TestReadExportWriteAndImportSchemaResilient(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "Group Containers", "MTLibrary.sqlite")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate macOS 26 schema: ZASSETURL instead of ZENCLOSUREURL, and no ZPLAYCOUNT.
	_, err = db.Exec(`
		CREATE TABLE ZMTPODCAST (
			Z_PK INTEGER PRIMARY KEY,
			ZTITLE TEXT,
			ZAUTHOR TEXT,
			ZFEEDURL TEXT,
			ZWEBPAGEURL TEXT,
			ZCATEGORY TEXT,
			ZSTOREID INTEGER,
			ZSUBSCRIBED INTEGER,
			ZISHIDDEN INTEGER,
			ZUPDATEDDATE REAL
		);
		CREATE TABLE ZMTEPISODE (
			Z_PK INTEGER PRIMARY KEY,
			ZPODCAST INTEGER,
			ZGUID TEXT,
			ZTITLE TEXT,
			ZPLAYHEAD REAL,
			ZDURATION REAL,
			ZPLAYSTATE INTEGER,
			ZLASTDATEPLAYED REAL,
			ZPUBDATE REAL,
			ZASSETURL TEXT
		);
		INSERT INTO ZMTPODCAST VALUES (1, 'Acquired', 'Ben & David', 'https://feeds.transistor.fm/acquired', 'https://www.acquired.fm', 'Business', 1050462261, 1, 0, 788918400);
		INSERT INTO ZMTPODCAST VALUES (2, 'Archived Show', 'Old Host', 'https://example.com/old.xml', '', 'Tech', 999, 0, 1, 700000000);
		INSERT INTO ZMTEPISODE VALUES (10, 1, 'guid-acq-1', 'TSMC', 1845.5, 14400, 1, 788918400, 788832000, 'https://example.com/tsmc.mp3');
	`)
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	exp, err := Read(dbPath, 50)
	if err != nil {
		t.Fatalf("Read failed: %v", err)
	}
	if len(exp.Shows) != 2 {
		t.Fatalf("expected 2 shows, got %d", len(exp.Shows))
	}
	if len(exp.RecentEpisodes) != 1 || exp.RecentEpisodes[0].AudioURL != "https://example.com/tsmc.mp3" {
		t.Fatalf("unexpected episodes: %+v", exp.RecentEpisodes)
	}

	jsonPath := filepath.Join(dir, "out", "apple-podcasts-export.json")
	opmlPath := filepath.Join(dir, "out", "apple-podcasts.opml")
	activeCount, err := exp.WriteFiles(jsonPath, opmlPath)
	if err != nil {
		t.Fatalf("WriteFiles failed: %v", err)
	}
	if activeCount != 1 {
		t.Fatalf("expected 1 active OPML feed, got %d", activeCount)
	}

	feeds, err := opml.ParseFile(opmlPath)
	if err != nil {
		t.Fatalf("ParseFile exported OPML failed: %v", err)
	}
	if len(feeds) != 1 || feeds[0].FeedURL != "https://feeds.transistor.fm/acquired" {
		t.Fatalf("unexpected OPML feeds: %+v", feeds)
	}

	st, err := store.Open(filepath.Join(dir, "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	sCount, eCount, err := exp.ImportIntoStore(st)
	if err != nil {
		t.Fatalf("ImportIntoStore failed: %v", err)
	}
	if sCount != 1 || eCount != 1 {
		t.Fatalf("imported (%d shows, %d eps), want (1, 1)", sCount, eCount)
	}
	subs, err := st.ListSubscriptions()
	if err != nil || len(subs) != 1 || subs[0].Title != "Acquired" {
		t.Fatalf("unexpected stored subscriptions: %+v (err=%v)", subs, err)
	}
	recent, err := st.RecentEpisodes(10)
	if err != nil || len(recent) != 1 || recent[0].PlayheadSec != 1845.5 {
		t.Fatalf("unexpected stored recent episodes: %+v (err=%v)", recent, err)
	}
}
