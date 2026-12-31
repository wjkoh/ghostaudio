package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/wjkoh/ghostaudio/internal/config"
	"github.com/wjkoh/ghostaudio/internal/daemon"
	"github.com/wjkoh/ghostaudio/internal/library"
	"github.com/wjkoh/ghostaudio/internal/podcasts/appleexport"
	"github.com/wjkoh/ghostaudio/internal/store"
	"github.com/wjkoh/ghostaudio/internal/transcribe"
	"github.com/wjkoh/ghostaudio/internal/tui"
)

var version = "dev"

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	var err error
	switch os.Args[1] {
	case "version", "--version", "-v":
		fmt.Printf("ghostaudio %s\n", version)
		return
	case "init":
		err = runInit(os.Args[2:])
	case "service":
		err = runService(os.Args[2:])
	case "tui":
		err = runTUI(os.Args[2:])
	case "serve":
		err = runServe(os.Args[2:])
	case "status":
		err = runGet("/api/v1/status", os.Args[2:])
	case "zones":
		err = runGet("/api/v1/zones", os.Args[2:])
	case "scan":
		err = runPost("/api/v1/scan", nil, os.Args[2:])
	case "play":
		err = runPlay(os.Args[2:])
	case "pause":
		err = runZoneCmd("/api/v1/pause", os.Args[2:])
	case "resume":
		err = runZoneCmd("/api/v1/resume", os.Args[2:])
	case "stop":
		err = runZoneCmd("/api/v1/stop", os.Args[2:])
	case "seek":
		err = runSeek(os.Args[2:])
	case "vol":
		err = runVol(os.Args[2:])
	case "rate":
		err = runRate(os.Args[2:])
	case "sleep":
		err = runSleep(os.Args[2:])
	case "subscribe":
		err = runSubscribe(os.Args[2:])
	case "import-opml":
		err = runImportOPML(os.Args[2:])
	case "sync-apple-podcasts":
		err = runSyncApplePodcasts(os.Args[2:])
	case "fetch-yt":
		err = runFetchYT(os.Args[2:])
	case "fetch-episode":
		err = runFetchEpisode(os.Args[2:])
	case "transcribe":
		err = runTranscribe(os.Args[2:])
	case "doctor":
		err = runDoctor(os.Args[2:])
	case "-h", "--help", "help":
		printUsage()
		return
	default:
		fmt.Fprintf(os.Stderr, "ghostaudio: unknown command %q\n\n", os.Args[1])
		printUsage()
		os.Exit(1)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "ghostaudio %s: %v\n", os.Args[1], err)
		os.Exit(1)
	}
}

func runInit(args []string) error {
	var cfgPath string
	var force bool
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.StringVar(&cfgPath, "config", config.DefaultConfigPath(), "output config.yaml path")
	fs.BoolVar(&force, "force", false, "overwrite existing config file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := config.WriteDefaultConfig(cfgPath, force); err != nil {
		return err
	}
	fmt.Printf("Wrote default configuration to %s\n", cfgPath)
	return nil
}

func runService(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: ghostaudio service <install|uninstall>")
	}
	home, _ := os.UserHomeDir()
	plistPath := filepath.Join(home, "Library", "LaunchAgents", "io.github.wjkoh.ghostaudio.plist")
	switch args[0] {
	case "install":
		if err := os.MkdirAll(filepath.Dir(plistPath), 0o755); err != nil {
			return err
		}
		exePath := filepath.Join(home, "Applications", "GhostAudio.app", "Contents", "MacOS", "ghostaudio")
		if _, err := os.Stat(exePath); err != nil {
			if cur, curErr := os.Executable(); curErr == nil {
				exePath = cur
			}
		}
		plist := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>io.github.wjkoh.ghostaudio</string>
  <key>ProgramArguments</key>
  <array>
    <string>%s</string>
    <string>serve</string>
    <string>--config</string>
    <string>%s</string>
  </array>
  <key>KeepAlive</key>
  <true/>
  <key>RunAtLoad</key>
  <true/>
  <key>ThrottleInterval</key>
  <integer>30</integer>
  <key>StandardOutPath</key>
  <string>%s/Library/Logs/ghostaudio.log</string>
  <key>StandardErrorPath</key>
  <string>%s/Library/Logs/ghostaudio.error.log</string>
</dict>
</plist>
`, xmlEscape(exePath), xmlEscape(config.DefaultConfigPath()), xmlEscape(home), xmlEscape(home))
		if err := os.WriteFile(plistPath, []byte(plist), 0o644); err != nil {
			return err
		}
		fmt.Printf("Installed LaunchAgent plist at %s\nLoad with: launchctl bootstrap gui/$(id -u) %s\n", plistPath, plistPath)
		return nil
	case "uninstall":
		if err := os.Remove(plistPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		fmt.Printf("Removed LaunchAgent plist %s\n", plistPath)
		return nil
	default:
		return fmt.Errorf("unknown service subcommand %q (expected install or uninstall)", args[0])
	}
}

func runTUI(args []string) error {
	cfg := config.Default()
	fs := flag.NewFlagSet("tui", flag.ContinueOnError)
	fs.StringVar(&cfg.ControlAddr, "control-addr", cfg.ControlAddr, "daemon control address")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return tui.Run(cfg.ControlAddr)
}

func runServe(args []string) error {
	cfgPath := extractConfigFlag(args, config.DefaultConfigPath())
	cfg, err := config.LoadOrDefault(cfgPath)
	if err != nil {
		return err
	}

	var libraryRoot string
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.StringVar(&cfgPath, "config", cfgPath, "path to config.yaml")
	fs.StringVar(&cfg.ControlAddr, "control-addr", cfg.ControlAddr, "loopback control and MCP listen address")
	fs.StringVar(&cfg.MediaAddr, "media-addr", cfg.MediaAddr, "LAN read-only media streamer listen address (only bound when --sonos=true)")
	fs.BoolVar(&cfg.SonosEnabled, "sonos", cfg.SonosEnabled, "enable Sonos S2 LAN discovery and tokenized HTTP media streamer")
	fs.StringVar(&cfg.StateDir, "state-dir", cfg.StateDir, "private chmod 700 state directory")
	fs.StringVar(&libraryRoot, "library-root", "", "override primary audio library directory")
	fs.StringVar(&cfg.GeminiKeyFile, "gemini-key-file", cfg.GeminiKeyFile, "optional path to Gemini API key file (GEMINI_API_KEY takes precedence)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if libraryRoot != "" {
		cfg.LibraryRoots = []string{libraryRoot}
	}

	srv, err := daemon.New(cfg, version)
	if err != nil {
		return err
	}
	defer srv.Close()

	if n, err := srv.ScanAndPersist(); err == nil {
		fmt.Fprintf(os.Stderr, "ghostaudio: indexed %d media files\n", n)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if cfg.SonosEnabled {
		go func() {
			for attempt, wait := range []time.Duration{0, 10 * time.Second, 30 * time.Second} {
				if wait > 0 {
					select {
					case <-ctx.Done():
						return
					case <-time.After(wait):
					}
				}
				n, err := srv.DiscoverSonos(ctx)
				if n > 0 {
					fmt.Fprintf(os.Stderr, "ghostaudio: discovered %d Sonos zone(s)\n", n)
					return
				}
				if err != nil {
					fmt.Fprintf(os.Stderr, "ghostaudio: Sonos discovery attempt %d failed: %v\n", attempt+1, err)
				}
			}
		}()
	}

	ctrlHTTP := &http.Server{
		Addr:              cfg.ControlAddr,
		Handler:           srv.ControlHandler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	var mediaHTTP *http.Server
	if cfg.SonosEnabled {
		mediaHTTP = &http.Server{
			Addr:              cfg.MediaAddr,
			Handler:           srv.MediaHandler(),
			ReadHeaderTimeout: 10 * time.Second,
		}
	}

	errCh := make(chan error, 2)
	go func() {
		if err := ctrlHTTP.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("control server: %w", err)
		}
	}()
	if mediaHTTP != nil {
		go func() {
			if err := mediaHTTP.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("media server: %w", err)
			}
		}()
		fmt.Fprintf(os.Stderr, "ghostaudio %s listening: control=http://%s (MCP at /mcp) media=http://%s\n", version, cfg.ControlAddr, cfg.MediaAddr)
	} else {
		fmt.Fprintf(os.Stderr, "ghostaudio %s listening: control=http://%s (MCP at /mcp, mac-only mode)\n", version, cfg.ControlAddr)
	}

	select {
	case <-ctx.Done():
	case err := <-errCh:
		return err
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = ctrlHTTP.Shutdown(shutdownCtx)
	if mediaHTTP != nil {
		_ = mediaHTTP.Shutdown(shutdownCtx)
	}
	return nil
}

func runPlay(args []string) error {
	cfg := config.Default()
	var zoneID, mediaID string
	var startSec float64
	var force bool
	fs := flag.NewFlagSet("play", flag.ContinueOnError)
	fs.StringVar(&cfg.ControlAddr, "control-addr", cfg.ControlAddr, "daemon control address")
	fs.StringVar(&zoneID, "zone", "mac-local", "target zone ID")
	fs.StringVar(&mediaID, "media-id", "", "catalog media_id to play")
	fs.Float64Var(&startSec, "start", 0, "start offset in seconds")
	fs.BoolVar(&force, "force", false, "override quiet-hours guardrail")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var path string
	if fs.NArg() > 0 {
		path = fs.Arg(0)
	}
	return doRequest(http.MethodPost, cfg.ControlAddr, "/api/v1/play", map[string]any{
		"zone_id":   zoneID,
		"media_id":  mediaID,
		"path":      path,
		"start_sec": startSec,
		"force":     force,
	})
}

func runZoneCmd(endpoint string, args []string) error {
	cfg := config.Default()
	var zoneID string
	fs := flag.NewFlagSet("zone", flag.ContinueOnError)
	fs.StringVar(&cfg.ControlAddr, "control-addr", cfg.ControlAddr, "daemon control address")
	fs.StringVar(&zoneID, "zone", "mac-local", "target zone ID")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return doRequest(http.MethodPost, cfg.ControlAddr, endpoint, map[string]any{"zone_id": zoneID})
}

func runSeek(args []string) error {
	cfg := config.Default()
	var zoneID string
	fs := flag.NewFlagSet("seek", flag.ContinueOnError)
	fs.StringVar(&cfg.ControlAddr, "control-addr", cfg.ControlAddr, "daemon control address")
	fs.StringVar(&zoneID, "zone", "mac-local", "target zone ID")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: ghostaudio seek [--zone ID] <seconds>")
	}
	sec, err := strconv.ParseFloat(fs.Arg(0), 64)
	if err != nil {
		return err
	}
	return doRequest(http.MethodPost, cfg.ControlAddr, "/api/v1/seek", map[string]any{"zone_id": zoneID, "sec": sec})
}

func runVol(args []string) error {
	cfg := config.Default()
	var zoneID string
	fs := flag.NewFlagSet("vol", flag.ContinueOnError)
	fs.StringVar(&cfg.ControlAddr, "control-addr", cfg.ControlAddr, "daemon control address")
	fs.StringVar(&zoneID, "zone", "mac-local", "target zone ID")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: ghostaudio vol [--zone ID] <0-100>")
	}
	vol, err := strconv.Atoi(fs.Arg(0))
	if err != nil {
		return err
	}
	return doRequest(http.MethodPost, cfg.ControlAddr, "/api/v1/volume", map[string]any{"zone_id": zoneID, "volume": vol})
}

func runRate(args []string) error {
	cfg := config.Default()
	var zoneID string
	fs := flag.NewFlagSet("rate", flag.ContinueOnError)
	fs.StringVar(&cfg.ControlAddr, "control-addr", cfg.ControlAddr, "daemon control address")
	fs.StringVar(&zoneID, "zone", "mac-local", "target zone ID")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: ghostaudio rate [--zone ID] <0.5-2.0>")
	}
	rate, err := strconv.ParseFloat(fs.Arg(0), 64)
	if err != nil {
		return err
	}
	return doRequest(http.MethodPost, cfg.ControlAddr, "/api/v1/rate", map[string]any{"zone_id": zoneID, "rate": rate})
}

func runSleep(args []string) error {
	cfg := config.Default()
	var zoneID string
	fs := flag.NewFlagSet("sleep", flag.ContinueOnError)
	fs.StringVar(&cfg.ControlAddr, "control-addr", cfg.ControlAddr, "daemon control address")
	fs.StringVar(&zoneID, "zone", "mac-local", "target zone ID")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: ghostaudio sleep [--zone ID] <minutes>")
	}
	mins, err := strconv.Atoi(fs.Arg(0))
	if err != nil {
		return err
	}
	return doRequest(http.MethodPost, cfg.ControlAddr, "/api/v1/sleep", map[string]any{"zone_id": zoneID, "minutes": mins})
}

func runSubscribe(args []string) error {
	cfg := config.Default()
	var title string
	fs := flag.NewFlagSet("subscribe", flag.ContinueOnError)
	fs.StringVar(&cfg.ControlAddr, "control-addr", cfg.ControlAddr, "daemon control address")
	fs.StringVar(&title, "title", "", "optional show title")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: ghostaudio subscribe <feed-url>")
	}
	return doRequest(http.MethodPost, cfg.ControlAddr, "/api/v1/subscribe", map[string]any{"feed_url": fs.Arg(0), "title": title})
}

func runImportOPML(args []string) error {
	cfg := config.Default()
	fs := flag.NewFlagSet("import-opml", flag.ContinueOnError)
	fs.StringVar(&cfg.ControlAddr, "control-addr", cfg.ControlAddr, "daemon control address")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: ghostaudio import-opml <file.opml>")
	}
	abs, err := filepath.Abs(fs.Arg(0))
	if err != nil {
		return err
	}
	return doRequest(http.MethodPost, cfg.ControlAddr, "/api/v1/import-opml", map[string]any{"path": abs})
}

func runSyncApplePodcasts(args []string) error {
	cfgPath := config.DefaultConfigPath()
	cfg, err := config.LoadOrDefault(cfgPath)
	if err != nil {
		cfg = config.Default()
	}
	dbPath := appleexport.DefaultDBPath()
	var exportOnly bool
	var limit int
	fs := flag.NewFlagSet("sync-apple-podcasts", flag.ContinueOnError)
	fs.StringVar(&cfgPath, "config", cfgPath, "config path")
	fs.StringVar(&dbPath, "db", dbPath, "path to Apple Podcasts MTLibrary.sqlite")
	fs.IntVar(&limit, "limit", 200, "maximum recent played episodes to extract")
	fs.BoolVar(&exportOnly, "export-only", false, "write OPML and JSON exports without importing into GhostAudio SQLite")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if loaded, err := config.LoadOrDefault(cfgPath); err == nil {
		cfg = loaded
	}

	exp, err := appleexport.Read(dbPath, limit)
	if err != nil {
		return err
	}
	jsonPath := filepath.Join(cfg.StateDir, "apple-podcasts-export.json")
	opmlPath := filepath.Join(cfg.StateDir, "apple-podcasts.opml")
	activeOPML, err := exp.WriteFiles(jsonPath, opmlPath)
	if err != nil {
		return err
	}

	var importedShows, importedEps int
	if !exportOnly {
		st, err := store.Open(filepath.Join(cfg.StateDir, "state.sqlite"))
		if err != nil {
			return err
		}
		defer st.Close()
		importedShows, importedEps, err = exp.ImportIntoStore(st)
		if err != nil {
			return err
		}
	}

	fmt.Printf("Extracted %d shows (%d active OPML feeds) and %d played episodes from Apple Podcasts:\n", len(exp.Shows), activeOPML, len(exp.RecentEpisodes))
	for _, s := range exp.Shows {
		fmt.Printf("  - %s (played %d/%d) %s\n", s.Title, s.EpisodesPlayed, s.EpisodesTotal, s.FeedURL)
	}
	if !exportOnly {
		fmt.Printf("\nImported %d active shows and %d recent episodes into %s\n", importedShows, importedEps, filepath.Join(cfg.StateDir, "state.sqlite"))
	}
	fmt.Printf("Wrote:\n  %s\n  %s\n", jsonPath, opmlPath)
	return nil
}

func runFetchYT(args []string) error {
	cfg := config.Default()
	var dest string
	fs := flag.NewFlagSet("fetch-yt", flag.ContinueOnError)
	fs.StringVar(&cfg.ControlAddr, "control-addr", cfg.ControlAddr, "daemon control address")
	fs.StringVar(&dest, "dest", "", "optional destination directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: ghostaudio fetch-yt <youtube-url>")
	}
	return doRequest(http.MethodPost, cfg.ControlAddr, "/api/v1/fetch-yt", map[string]any{"url": fs.Arg(0), "dest_dir": dest})
}

func runFetchEpisode(args []string) error {
	cfg := config.Default()
	var showTitle, epTitle, guid, transcriptURL, dest, lang string
	var doTranscribe bool
	fs := flag.NewFlagSet("fetch-episode", flag.ContinueOnError)
	fs.StringVar(&cfg.ControlAddr, "control-addr", cfg.ControlAddr, "daemon control address")
	fs.StringVar(&showTitle, "show", "", "podcast show title")
	fs.StringVar(&epTitle, "title", "", "episode title")
	fs.StringVar(&guid, "guid", "", "optional RSS episode GUID")
	fs.StringVar(&transcriptURL, "transcript-url", "", "optional Podcasting 2.0 VTT/SRT transcript URL")
	fs.StringVar(&dest, "dest", "", "optional destination directory")
	fs.BoolVar(&doTranscribe, "transcribe", false, "transcribe via Gemini Transcribe 1 when no free RSS transcript exists")
	fs.StringVar(&lang, "lang", "", "optional primary language hint (e.g. en, ko)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: ghostaudio fetch-episode [--show NAME] [--title TITLE] [--transcript-url URL] [--transcribe] <enclosure-url>")
	}
	return doRequest(http.MethodPost, cfg.ControlAddr, "/api/v1/fetch-episode", map[string]any{
		"enclosure_url":  fs.Arg(0),
		"show_title":     showTitle,
		"title":          epTitle,
		"guid":           guid,
		"transcript_url": transcriptURL,
		"dest_dir":       dest,
		"transcribe":     doTranscribe,
		"language_hint":  lang,
	})
}

func runTranscribe(args []string) error {
	cfgPath := config.DefaultConfigPath()
	cfg, err := config.LoadOrDefault(cfgPath)
	if err != nil {
		cfg = config.Default()
	}
	var lang string
	var force, local bool
	fs := flag.NewFlagSet("transcribe", flag.ContinueOnError)
	fs.StringVar(&cfg.ControlAddr, "control-addr", cfg.ControlAddr, "daemon control address")
	fs.StringVar(&cfgPath, "config", cfgPath, "config path (used with --local)")
	fs.StringVar(&cfg.GeminiKeyFile, "gemini-key-file", cfg.GeminiKeyFile, "Gemini API key file (used with --local)")
	fs.StringVar(&lang, "lang", "", "optional primary language hint (e.g. en, ko)")
	fs.BoolVar(&force, "force", false, "consent to cloud transcription for local music files")
	fs.BoolVar(&local, "local", false, "transcribe directly into local SQLite state without calling the daemon")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: ghostaudio transcribe [--local] [--force] [--lang ko] <media-id>")
	}
	mediaID := fs.Arg(0)
	if !local {
		return doRequest(http.MethodPost, cfg.ControlAddr, "/api/v1/transcribe", map[string]any{
			"media_id":      mediaID,
			"language_hint": lang,
			"force":         force,
		})
	}

	if loaded, err := config.LoadOrDefault(cfgPath); err == nil {
		if cfg.GeminiKeyFile != "" {
			loaded.GeminiKeyFile = cfg.GeminiKeyFile
		}
		cfg = loaded
	}
	cat := library.NewCatalog(cfg)
	if _, err := cat.Scan(); err != nil {
		return err
	}
	item, ok := cat.Get(mediaID)
	if !ok {
		return fmt.Errorf("media_id %q not found", mediaID)
	}
	if !force && !cfg.AllowsAutoTranscribe(item.SourceType) {
		return fmt.Errorf("source_type %q requires --force consent for cloud transcription", item.SourceType)
	}
	apiKey, _, err := cfg.ResolveGeminiAPIKey()
	if err != nil {
		return err
	}
	st, err := store.Open(filepath.Join(cfg.StateDir, "state.sqlite"))
	if err != nil {
		return err
	}
	defer st.Close()
	_ = st.UpsertMedia(item)

	day := time.Now().UTC().Format("2006-01-02")
	used, _ := st.DailyTranscribedMinutes(day)
	durMins := item.DurationSec / 60.0
	if !force && cfg.MaxTranscribeMinsPerDay > 0 && used+durMins > float64(cfg.MaxTranscribeMinsPerDay) {
		return fmt.Errorf("daily transcription cap (%d min) would be exceeded (used=%.1f, file=%.1f)", cfg.MaxTranscribeMinsPerDay, used, durMins)
	}

	client := transcribe.NewGeminiClient(apiKey)
	segs, err := client.TranscribeFile(context.Background(), item.Path, transcribe.Options{LanguageHint: lang})
	if err != nil {
		return err
	}
	if err := st.ReplaceTranscriptSegments(item.ID, "gemini", segs); err != nil {
		return err
	}
	_ = st.RecordTranscribedMinutes(day, durMins)
	out, _ := json.Marshal(map[string]any{"media_id": item.ID, "title": item.Title, "segments": len(segs), "source": "gemini"})
	fmt.Println(string(out))
	return nil
}

func runGet(endpoint string, args []string) error {
	cfg := config.Default()
	fs := flag.NewFlagSet("get", flag.ContinueOnError)
	fs.StringVar(&cfg.ControlAddr, "control-addr", cfg.ControlAddr, "daemon control address")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return doRequest(http.MethodGet, cfg.ControlAddr, endpoint, nil)
}

func runPost(endpoint string, body any, args []string) error {
	cfg := config.Default()
	fs := flag.NewFlagSet("post", flag.ContinueOnError)
	fs.StringVar(&cfg.ControlAddr, "control-addr", cfg.ControlAddr, "daemon control address")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return doRequest(http.MethodPost, cfg.ControlAddr, endpoint, body)
}

func doRequest(method, addr, endpoint string, payload any) error {
	var bodyReader io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, "http://"+addr+endpoint, bodyReader)
	if err != nil {
		return err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := &http.Client{Timeout: 15 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("connect to daemon at %s: %w", addr, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("daemon returned %d: %s", resp.StatusCode, string(body))
	}
	fmt.Println(string(body))
	return nil
}

func runDoctor(args []string) error {
	cfg, err := config.LoadOrDefault(config.DefaultConfigPath())
	if err != nil {
		cfg = config.Default()
	}
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.StringVar(&cfg.GeminiKeyFile, "gemini-key-file", cfg.GeminiKeyFile, "optional path to Gemini API key file")
	if err := fs.Parse(args); err != nil {
		return err
	}

	check := func(name, level, detail string) {
		fmt.Printf("[%s] %-22s %s\n", level, name, detail)
	}

	for _, root := range cfg.LibraryRoots {
		if _, err := os.Stat(root); err == nil {
			check("library-root", "OK", root)
		} else {
			check("library-root", "WARN", err.Error())
		}
	}

	if p, err := cfg.ResolveHelper("yt-dlp"); err == nil {
		check("yt-dlp-helper", "OK", p)
	} else {
		check("yt-dlp-helper", "OPT", "optional: install yt-dlp to enable fetch-yt")
	}

	if _, source, err := cfg.ResolveGeminiAPIKey(); err == nil {
		check("gemini-api-key", "OK", source)
	} else {
		check("gemini-api-key", "OPT", "optional: set GEMINI_API_KEY or --gemini-key-file for Tier 2 transcription")
	}

	return nil
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func extractConfigFlag(args []string, fallback string) string {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--config" || a == "-config" {
			if i+1 < len(args) {
				return args[i+1]
			}
		} else if strings.HasPrefix(a, "--config=") {
			return strings.TrimPrefix(a, "--config=")
		} else if strings.HasPrefix(a, "-config=") {
			return strings.TrimPrefix(a, "-config=")
		}
	}
	return fallback
}

func printUsage() {
	fmt.Print(`ghostaudio: macOS-native audio daemon, Sonos S2 controller, CLI, TUI, and read-only MCP server

Usage:
  ghostaudio version                         Print version
  ghostaudio init [--force]                  Generate default ~/.config/ghostaudio/config.yaml
  ghostaudio service <install|uninstall>     Install or remove macOS LaunchAgent plist
  ghostaudio serve [flags]                   Start loopback control + MCP + optional Sonos LAN daemon
  ghostaudio tui                             Launch interactive Bubble Tea TUI client
  ghostaudio status|zones|scan               Inspect active zones or rescan media roots
  ghostaudio play [--zone ID] <path|--media-id ID>
  ghostaudio pause|resume|stop [--zone ID]
  ghostaudio seek|vol|rate|sleep [--zone ID] <value>
  ghostaudio subscribe <feed-url>            Follow a podcast RSS feed in the daemon
  ghostaudio import-opml <file.opml>         Import podcast subscriptions from any OPML file
  ghostaudio sync-apple-podcasts             One-shot read-only export & import from macOS Apple Podcasts
  ghostaudio fetch-yt <youtube-url>          Download native M4A audio, chapters, and captions
  ghostaudio fetch-episode <enclosure-url>   Download podcast episode audio and optional transcript
  ghostaudio transcribe [--force] <media-id> Transcribe via Gemini Transcribe 1
  ghostaudio doctor                          Verify media roots and optional integrations
`)
}
