package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	_ "github.com/mattn/go-sqlite3"

	"github.com/wjkoh/ghostaudio/internal/config"
)

func TestInitServiceDoctorAndHelpers(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("GEMINI_API_KEY", "")

	// runInit creates config, refuses overwrite without --force, succeeds with --force.
	cfgPath := filepath.Join(tmpHome, ".config", "ghostaudio", "config.yaml")
	if err := runInit([]string{"--config", cfgPath}); err != nil {
		t.Fatalf("runInit create: %v", err)
	}
	if err := runInit([]string{"--config", cfgPath}); err == nil {
		t.Fatalf("expected runInit without --force to fail when file exists")
	}
	if err := runInit([]string{"--config", cfgPath, "--force"}); err != nil {
		t.Fatalf("runInit --force: %v", err)
	}

	// runService install, uninstall, and bad args.
	if err := runService(nil); err == nil {
		t.Fatalf("expected usage error for empty runService")
	}
	if err := runService([]string{"bogus"}); err == nil {
		t.Fatalf("expected error for unknown service subcommand")
	}
	if err := runService([]string{"install"}); err != nil {
		t.Fatalf("runService install: %v", err)
	}
	plistPath := filepath.Join(tmpHome, "Library", "LaunchAgents", "io.github.wjkoh.ghostaudio.plist")
	rawPlist, err := os.ReadFile(plistPath)
	if err != nil || !strings.Contains(string(rawPlist), "io.github.wjkoh.ghostaudio") {
		t.Fatalf("expected valid LaunchAgent plist at %s: %v", plistPath, err)
	}
	if err := runService([]string{"uninstall"}); err != nil {
		t.Fatalf("runService uninstall: %v", err)
	}
	if _, err := os.Stat(plistPath); !os.IsNotExist(err) {
		t.Fatalf("expected plist removed after uninstall")
	}

	// runDoctor checks configured library roots and optional keys cleanly.
	keyFile := filepath.Join(tmpHome, "gemini.key")
	if err := os.WriteFile(keyFile, []byte("test-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runDoctor([]string{"--gemini-key-file", keyFile}); err != nil {
		t.Fatalf("runDoctor: %v", err)
	}

	// xmlEscape and extractConfigFlag helpers.
	if got := xmlEscape(`a&b<c>"d"`); got != "a&amp;b&lt;c&gt;&#34;d&#34;" {
		t.Fatalf("xmlEscape = %q", got)
	}
	if got := extractConfigFlag([]string{"--sonos=false", "--config", "/tmp/a.yaml"}, "/default.yaml"); got != "/tmp/a.yaml" {
		t.Fatalf("extractConfigFlag space = %q", got)
	}
	if got := extractConfigFlag([]string{"--config=/tmp/b.yaml"}, "/default.yaml"); got != "/tmp/b.yaml" {
		t.Fatalf("extractConfigFlag eq = %q", got)
	}
	if got := extractConfigFlag([]string{"--sonos=false"}, "/default.yaml"); got != "/default.yaml" {
		t.Fatalf("extractConfigFlag fallback = %q", got)
	}

	printUsage()
}

func TestCLIDaemonSubcommandsAgainstMockServer(t *testing.T) {
	var mu sync.Mutex
	seen := make(map[string]map[string]any)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		seen[r.Method+" "+r.URL.Path] = body
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	opmlPath := filepath.Join(t.TempDir(), "feeds.opml")
	_ = os.WriteFile(opmlPath, []byte(`<opml version="2.0"><body></body></opml>`), 0o600)

	cases := []struct {
		name string
		fn   func() error
		key  string
	}{
		{"status", func() error { return runGet("/api/v1/status", []string{"--control-addr", addr}) }, "GET /api/v1/status"},
		{"scan", func() error { return runPost("/api/v1/scan", nil, []string{"--control-addr", addr}) }, "POST /api/v1/scan"},
		{"play", func() error {
			return runPlay([]string{"--control-addr", addr, "--zone", "bedroom", "--media-id", "m1", "--start", "12.5", "--repeat", "2", "--force"})
		}, "POST /api/v1/play"},
		{"queue-list", func() error { return runQueue([]string{"list", "--control-addr", addr, "--zone", "office"}) }, "GET /api/v1/queue"},
		{"queue-add", func() error {
			return runQueue([]string{"add", "--control-addr", addr, "--zone", "office", "--album", "Calm"})
		}, "POST /api/v1/queue/add"},
		{"queue-clear", func() error { return runQueue([]string{"clear", "--control-addr", addr, "--zone", "office"}) }, "POST /api/v1/queue/clear"},
		{"next", func() error { return runZoneCmd("/api/v1/next", []string{"--control-addr", addr, "--zone", "office"}) }, "POST /api/v1/next"},
		{"group", func() error {
			return runGroup([]string{"--control-addr", addr, "--with", "living-room", "office"})
		}, "POST /api/v1/group"},
		{"ungroup", func() error { return runUngroup([]string{"--control-addr", addr, "office"}) }, "POST /api/v1/ungroup"},
		{"history", func() error { return runHistory([]string{"--control-addr", addr, "--limit", "10"}) }, "GET /api/v1/history"},
		{"stage-yt", func() error { return runStageYT([]string{"--control-addr", addr, "https://youtu.be/abc"}) }, "POST /api/v1/stage-yt"},
		{"pause", func() error {
			return runZoneCmd("/api/v1/pause", []string{"--control-addr", addr, "--zone", "bedroom"})
		}, "POST /api/v1/pause"},
		{"seek", func() error { return runSeek([]string{"--control-addr", addr, "--zone", "bedroom", "45.5"}) }, "POST /api/v1/seek"},
		{"vol", func() error { return runVol([]string{"--control-addr", addr, "--zone", "bedroom", "22"}) }, "POST /api/v1/volume"},
		{"rate", func() error { return runRate([]string{"--control-addr", addr, "--zone", "mac-local", "1.25"}) }, "POST /api/v1/rate"},
		{"sleep", func() error { return runSleep([]string{"--control-addr", addr, "--zone", "bedroom", "20"}) }, "POST /api/v1/sleep"},
		{"subscribe", func() error {
			return runSubscribe([]string{"--control-addr", addr, "--title", "Show", "https://example.com/feed.xml"})
		}, "POST /api/v1/subscribe"},
		{"import-opml", func() error { return runImportOPML([]string{"--control-addr", addr, opmlPath}) }, "POST /api/v1/import-opml"},
		{"fetch-yt", func() error {
			return runFetchYT([]string{"--control-addr", addr, "--dest", "/tmp", "https://youtu.be/abc"})
		}, "POST /api/v1/fetch-yt"},
		{"fetch-episode", func() error {
			return runFetchEpisode([]string{"--control-addr", addr, "--show", "Naval", "--title", "Ep1", "--transcribe", "https://example.com/ep1.mp3"})
		}, "POST /api/v1/fetch-episode"},
		{"transcribe", func() error {
			return runTranscribe([]string{"--control-addr", addr, "--lang", "ko", "--force", "media123"})
		}, "POST /api/v1/transcribe"},
	}

	for _, tc := range cases {
		if err := tc.fn(); err != nil {
			t.Errorf("%s failed: %v", tc.name, err)
		}
		mu.Lock()
		_, ok := seen[tc.key]
		mu.Unlock()
		if !ok {
			t.Errorf("%s did not hit %s", tc.name, tc.key)
		}
	}

	// Argument validation checks.
	if err := runSeek([]string{"--control-addr", addr}); err == nil {
		t.Errorf("expected usage error for runSeek without args")
	}
	if err := runVol([]string{"--control-addr", addr, "notanumber"}); err == nil {
		t.Errorf("expected parse error for runVol")
	}
	if err := runRate([]string{"--control-addr", addr}); err == nil {
		t.Errorf("expected usage error for runRate")
	}
	if err := runSleep([]string{"--control-addr", addr}); err == nil {
		t.Errorf("expected usage error for runSleep")
	}
	if err := runSubscribe([]string{"--control-addr", addr}); err == nil {
		t.Errorf("expected usage error for runSubscribe")
	}
	if err := runImportOPML([]string{"--control-addr", addr}); err == nil {
		t.Errorf("expected usage error for runImportOPML")
	}
	if err := runFetchYT([]string{"--control-addr", addr}); err == nil {
		t.Errorf("expected usage error for runFetchYT")
	}
	if err := runStageYT([]string{"--control-addr", addr}); err == nil {
		t.Errorf("expected usage error for runStageYT")
	}
	if err := runGroup([]string{"--control-addr", addr}); err == nil {
		t.Errorf("expected usage error for runGroup")
	}
	if err := runUngroup([]string{"--control-addr", addr}); err == nil {
		t.Errorf("expected usage error for runUngroup")
	}
	if err := runFetchEpisode([]string{"--control-addr", addr}); err == nil {
		t.Errorf("expected usage error for runFetchEpisode")
	}
	if err := runTranscribe([]string{"--control-addr", addr}); err == nil {
		t.Errorf("expected usage error for runTranscribe")
	}

	// Non-2xx error propagation from daemon.
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"forbidden"}`, http.StatusForbidden)
	}))
	defer errSrv.Close()
	if err := doRequest(http.MethodGet, strings.TrimPrefix(errSrv.URL, "http://"), "/api/v1/status", nil); err == nil {
		t.Errorf("expected error for HTTP 403 response")
	}
}

func TestRunSyncApplePodcastsCLI(t *testing.T) {
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	cfgPath := filepath.Join(tmp, "config.yaml")
	if err := config.WriteDefaultConfig(cfgPath, true); err != nil {
		t.Fatal(err)
	}
	rawCfg, _ := os.ReadFile(cfgPath)
	updatedCfg := strings.Replace(string(rawCfg), config.Default().StateDir, stateDir, 1)
	if err := os.WriteFile(cfgPath, []byte(updatedCfg), 0o600); err != nil {
		t.Fatal(err)
	}

	appleDB := filepath.Join(tmp, "MTLibrary.sqlite")
	db, err := sql.Open("sqlite3", appleDB)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		CREATE TABLE ZMTPODCAST (Z_PK INT, ZTITLE TEXT, ZAUTHOR TEXT, ZFEEDURL TEXT, ZSUBSCRIBED INT);
		CREATE TABLE ZMTEPISODE (Z_PK INT, ZPODCAST INT, ZGUID TEXT, ZTITLE TEXT, ZPLAYHEAD REAL, ZDURATION REAL, ZLASTDATEPLAYED REAL);
		INSERT INTO ZMTPODCAST VALUES (1, 'Systems Pod', 'Host', 'https://example.com/sys.xml', 1);
		INSERT INTO ZMTEPISODE VALUES (10, 1, 'g-1', 'Ep 1', 120, 1800, 788918400);
	`)
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	if err := runSyncApplePodcasts([]string{"--config", cfgPath, "--db", appleDB}); err != nil {
		t.Fatalf("runSyncApplePodcasts: %v", err)
	}
	for _, f := range []string{"apple-podcasts-export.json", "apple-podcasts.opml", "state.sqlite"} {
		if _, err := os.Stat(filepath.Join(stateDir, f)); err != nil {
			t.Fatalf("expected output %s: %v", f, err)
		}
	}

	// runTranscribe --local validation error paths (missing media_id, bad config in runServe).
	if err := runTranscribe([]string{"--local", "--config", cfgPath, "nonexistent-id"}); err == nil {
		t.Fatalf("expected error for missing media_id in local transcribe")
	}
	badCfg := filepath.Join(tmp, "bad.yaml")
	_ = os.WriteFile(badCfg, []byte(":::bad-yaml\n\t["), 0o600)
	if err := runServe([]string{"--config", badCfg}); err == nil {
		t.Fatalf("expected error for malformed config in runServe")
	}
}
