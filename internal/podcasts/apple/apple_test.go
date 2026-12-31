package apple

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/mattn/go-sqlite3"
)

func TestSyntheticMTLibrarySnapshotAndTTMLParser(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "MTLibrary.sqlite")
	db, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		CREATE TABLE ZMTPODCAST (Z_PK INTEGER PRIMARY KEY, ZTITLE TEXT, ZAUTHOR TEXT, ZFEEDURL TEXT);
		CREATE TABLE ZMTEPISODE (Z_PK INTEGER PRIMARY KEY, ZUUID TEXT, ZPODCAST INTEGER, ZTITLE TEXT, ZENCLOSUREURL TEXT, ZDURATION REAL, ZPLAYHEAD REAL, ZPLAYCOUNT INTEGER, ZLASTDATEPLAYED REAL);
		INSERT INTO ZMTPODCAST VALUES (1, 'Audio Engineering', 'Alice Smith', 'https://example.com/audio.xml');
		INSERT INTO ZMTEPISODE VALUES (10, 'uuid-10', 1, 'Episode 10', 'https://example.com/ep10.mp3', 3600, 425.5, 0, 788918400);
	`)
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	snap, err := ReadSnapshot(dbPath)
	if err != nil {
		t.Fatalf("ReadSnapshot failed: %v", err)
	}
	if len(snap.Subscriptions) != 1 || snap.Subscriptions[0].Title != "Audio Engineering" {
		t.Fatalf("unexpected subscriptions: %+v", snap.Subscriptions)
	}
	if len(snap.Episodes) != 1 || snap.Episodes[0].PlayheadSec != 425.5 {
		t.Fatalf("unexpected episodes: %+v", snap.Episodes)
	}
	if snap.Episodes[0].LastPlayedAt != CoreDataToUnix(788918400) {
		t.Fatalf("unexpected CoreData epoch conversion: %d", snap.Episodes[0].LastPlayedAt)
	}

	ttml := `<?xml version="1.0" encoding="UTF-8"?>
<tt xmlns="http://www.w3.org/ns/ttml" xmlns:ttm="http://www.w3.org/ns/ttml#metadata">
  <body><div>
    <p begin="00:00:02.500" end="00:00:06.000" ttm:agent="SPEAKER_1"><span>Hello</span> <span>world</span></p>
    <p begin="12.5s" end="18.0s">Testing fractional seconds.</p>
  </div></body>
</tt>`
	segs, err := ParseTTML(strings.NewReader(ttml))
	if err != nil {
		t.Fatalf("ParseTTML failed: %v", err)
	}
	if len(segs) != 2 || segs[0].Text != "Hello world" || segs[0].Speaker != "SPEAKER_1" || segs[1].StartSec != 12.5 {
		t.Fatalf("unexpected TTML segments: %+v", segs)
	}
}

func TestReadSnapshotWithoutZEnclosureURLColumn(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "MTLibrary.sqlite")
	db, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		CREATE TABLE ZMTPODCAST (Z_PK INTEGER PRIMARY KEY, ZTITLE TEXT, ZAUTHOR TEXT, ZFEEDURL TEXT);
		CREATE TABLE ZMTEPISODE (Z_PK INTEGER PRIMARY KEY, ZUUID TEXT, ZPODCAST INTEGER, ZTITLE TEXT, ZASSETURL TEXT, ZDURATION REAL, ZPLAYHEAD REAL, ZPLAYCOUNT INTEGER, ZLASTDATEPLAYED REAL);
		INSERT INTO ZMTPODCAST VALUES (1, 'Modern Show', 'Bob', 'https://example.com/modern.xml');
		INSERT INTO ZMTEPISODE VALUES (20, 'uuid-20', 1, 'Episode 20', 'https://example.com/ep20.mp3', 1800, 120, 1, 788918400);
	`)
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	snap, err := ReadSnapshot(dbPath)
	if err != nil {
		t.Fatalf("ReadSnapshot without ZENCLOSUREURL failed: %v", err)
	}
	if len(snap.Episodes) != 1 || snap.Episodes[0].EnclosureURL != "https://example.com/ep20.mp3" {
		t.Fatalf("unexpected episodes: %+v", snap.Episodes)
	}
}
