package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/wjkoh/ghostaudio/internal/config"
	"github.com/wjkoh/ghostaudio/internal/daemon"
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

func runServe(args []string) error {
	cfg := config.Default()
	var libraryRoot string
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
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

	if n, err := srv.Catalog().Scan(); err == nil {
		fmt.Fprintf(os.Stderr, "ghostaudio: indexed %d media files\n", n)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if cfg.SonosEnabled {
		go func() {
			if n, err := srv.DiscoverSonos(ctx); err == nil && n > 0 {
				fmt.Fprintf(os.Stderr, "ghostaudio: discovered %d Sonos zone(s)\n", n)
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
	client := &http.Client{Timeout: 10 * time.Second}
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
	cfg := config.Default()
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.StringVar(&cfg.GeminiKeyFile, "gemini-key-file", cfg.GeminiKeyFile, "optional path to Gemini API key file")
	if err := fs.Parse(args); err != nil {
		return err
	}

	home, _ := os.UserHomeDir()
	podcastsDB := filepath.Join(home, "Library", "Group Containers", "243LU875E5.groups.com.apple.podcasts", "Documents", "MTLibrary.sqlite")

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

	if f, err := os.Open(podcastsDB); err == nil {
		_ = f.Close()
		check("apple-podcasts-tcc", "OK", podcastsDB)
	} else {
		check("apple-podcasts-tcc", "OPT", "optional: grant Full Disk Access to enable Apple Podcasts iCloud sync")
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

func printUsage() {
	fmt.Print(`ghostaudio: macOS-native audio daemon, Sonos S2 controller, CLI, TUI, and read-only MCP server

Usage:
  ghostaudio version                         Print version
  ghostaudio serve [flags]                   Start loopback control + MCP + optional Sonos LAN daemon
  ghostaudio status                          Show active status across all zones
  ghostaudio zones                           List macOS CoreAudio devices and Sonos zones
  ghostaudio scan                            Rescan configured audio library roots
  ghostaudio play [--zone ID] <path|--media-id ID>  Play audio on mac-local or a Sonos zone
  ghostaudio pause|resume|stop [--zone ID]   Control active playback
  ghostaudio seek [--zone ID] <seconds>      Seek to timestamp in seconds
  ghostaudio vol [--zone ID] <0-100>         Set room volume within safety cap
  ghostaudio rate [--zone ID] <0.5-2.0>      Set pitch-preserved playback speed on mac-local
  ghostaudio sleep [--zone ID] <minutes>     Set sleep timer (0 cancels)
  ghostaudio doctor                          Verify media roots and optional integrations
`)
}
