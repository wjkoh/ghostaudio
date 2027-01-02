package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/wjkoh/ghostaudio/internal/config"
	"github.com/wjkoh/ghostaudio/internal/library"
	"github.com/wjkoh/ghostaudio/internal/podcasts/appleexport"
	"github.com/wjkoh/ghostaudio/internal/store"
	"github.com/wjkoh/ghostaudio/internal/transcribe"
)

func runPlay(args []string) error {
	cfg := config.Default()
	var zoneID, mediaID, album string
	var startSec float64
	var repeat int
	var force, repeatQueue bool
	fs := flag.NewFlagSet("play", flag.ContinueOnError)
	fs.StringVar(&cfg.ControlAddr, "control-addr", cfg.ControlAddr, "daemon control address")
	fs.StringVar(&zoneID, "zone", "mac-local", "target zone ID")
	fs.StringVar(&mediaID, "media-id", "", "catalog media_id to play")
	fs.StringVar(&album, "album", "", "catalog album name to play and queue in order")
	fs.Float64Var(&startSec, "start", 0, "start offset in seconds")
	fs.IntVar(&repeat, "repeat", 1, "total full plays (e.g. 2 plays twice, -1 loops until stopped)")
	fs.BoolVar(&repeatQueue, "repeat-queue", false, "loop the entire zone queue continuously until cleared or stopped")
	fs.BoolVar(&force, "force", false, "override quiet-hours guardrail")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var path string
	if fs.NArg() > 0 {
		path = fs.Arg(0)
	}
	payload := map[string]any{
		"zone_id":   zoneID,
		"media_id":  mediaID,
		"album":     album,
		"path":      path,
		"start_sec": startSec,
		"repeat":    repeat,
		"force":     force,
	}
	if repeatQueue {
		payload["repeat_queue"] = true
	}
	return doRequest(http.MethodPost, cfg.ControlAddr, "/api/v1/play", payload)
}

func runQueue(args []string) error {
	sub := "list"
	rest := args
	if len(args) > 0 && (args[0] == "list" || args[0] == "add" || args[0] == "clear" || args[0] == "repeat") {
		sub = args[0]
		rest = args[1:]
	}
	cfg := config.Default()
	var zoneID, mediaID, album string
	var startSec float64
	var repeat int
	fs := flag.NewFlagSet("queue "+sub, flag.ContinueOnError)
	fs.StringVar(&cfg.ControlAddr, "control-addr", cfg.ControlAddr, "daemon control address")
	fs.StringVar(&zoneID, "zone", "mac-local", "target zone ID")
	if sub == "add" {
		fs.StringVar(&mediaID, "media-id", "", "catalog media_id to enqueue")
		fs.StringVar(&album, "album", "", "catalog album name to enqueue")
		fs.Float64Var(&startSec, "start", 0, "start offset in seconds")
		fs.IntVar(&repeat, "repeat", 1, "total full plays for queued item(s)")
	}
	if err := fs.Parse(rest); err != nil {
		return err
	}
	switch sub {
	case "list":
		return doRequest(http.MethodGet, cfg.ControlAddr, "/api/v1/queue?zone_id="+zoneID, nil)
	case "clear":
		return doRequest(http.MethodPost, cfg.ControlAddr, "/api/v1/queue/clear", map[string]any{"zone_id": zoneID})
	case "repeat":
		if fs.NArg() < 1 {
			return fmt.Errorf("usage: ghostaudio queue repeat [--zone ID] <on|off>")
		}
		v := strings.ToLower(strings.TrimSpace(fs.Arg(0)))
		var enabled bool
		switch v {
		case "on", "true", "1", "yes":
			enabled = true
		case "off", "false", "0", "no":
			enabled = false
		default:
			return fmt.Errorf("invalid repeat value %q (use on or off)", fs.Arg(0))
		}
		return doRequest(http.MethodPost, cfg.ControlAddr, "/api/v1/queue/repeat", map[string]any{
			"zone_id": zoneID,
			"enabled": enabled,
		})
	case "add":
		var path string
		if fs.NArg() > 0 {
			path = fs.Arg(0)
		}
		return doRequest(http.MethodPost, cfg.ControlAddr, "/api/v1/queue/add", map[string]any{
			"zone_id":   zoneID,
			"media_id":  mediaID,
			"album":     album,
			"path":      path,
			"start_sec": startSec,
			"repeat":    repeat,
		})
	default:
		return fmt.Errorf("usage: ghostaudio queue <list|add|clear|repeat> [--zone ID]")
	}
}

func runGroup(args []string) error {
	cfg := config.Default()
	var withZone string
	fs := flag.NewFlagSet("group", flag.ContinueOnError)
	fs.StringVar(&cfg.ControlAddr, "control-addr", cfg.ControlAddr, "daemon control address")
	fs.StringVar(&withZone, "with", "", "coordinator zone ID to join")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 || withZone == "" {
		return fmt.Errorf("usage: ghostaudio group <member-zone> --with <coordinator-zone>")
	}
	return doRequest(http.MethodPost, cfg.ControlAddr, "/api/v1/group", map[string]any{
		"zone_id":             fs.Arg(0),
		"coordinator_zone_id": withZone,
	})
}

func runUngroup(args []string) error {
	cfg := config.Default()
	fs := flag.NewFlagSet("ungroup", flag.ContinueOnError)
	fs.StringVar(&cfg.ControlAddr, "control-addr", cfg.ControlAddr, "daemon control address")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: ghostaudio ungroup <zone>")
	}
	return doRequest(http.MethodPost, cfg.ControlAddr, "/api/v1/ungroup", map[string]any{"zone_id": fs.Arg(0)})
}

func runHistory(args []string) error {
	cfg := config.Default()
	var limit int
	fs := flag.NewFlagSet("history", flag.ContinueOnError)
	fs.StringVar(&cfg.ControlAddr, "control-addr", cfg.ControlAddr, "daemon control address")
	fs.IntVar(&limit, "limit", 25, "maximum completed events to show")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return doRequest(http.MethodGet, cfg.ControlAddr, fmt.Sprintf("/api/v1/history?limit=%d", limit), nil)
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

func runStageYT(args []string) error {
	cfg := config.Default()
	var stagingDir string
	fs := flag.NewFlagSet("stage-yt", flag.ContinueOnError)
	fs.StringVar(&cfg.ControlAddr, "control-addr", cfg.ControlAddr, "daemon control address")
	fs.StringVar(&stagingDir, "dir", "", "optional staging directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: ghostaudio stage-yt <youtube-url>")
	}
	return doRequest(http.MethodPost, cfg.ControlAddr, "/api/v1/stage-yt", map[string]any{"url": fs.Arg(0), "staging_dir": stagingDir})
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
