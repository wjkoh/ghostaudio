package main

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/wjkoh/ghostaudio/internal/config"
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
	case "next":
		err = runZoneCmd("/api/v1/next", os.Args[2:])
	case "queue":
		err = runQueue(os.Args[2:])
	case "group":
		err = runGroup(os.Args[2:])
	case "ungroup":
		err = runUngroup(os.Args[2:])
	case "history":
		err = runHistory(os.Args[2:])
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
	case "stage-yt":
		err = runStageYT(os.Args[2:])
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
  ghostaudio play [--zone ID] [--repeat N] [--repeat-queue] [--album NAME] <path|--media-id ID>
  ghostaudio queue <list|add|clear|repeat> [flags]  Manage per-zone playback queues and queue repeat
  ghostaudio next [--zone ID]                Skip to the next queued track
  ghostaudio group <zone> --with <coord>     Hardware-sync a Sonos room onto a coordinator
  ghostaudio ungroup <zone>                  Detach a grouped Sonos room into standalone mode
  ghostaudio history [--limit N]             Show completed playback history events
  ghostaudio pause|resume|stop [--zone ID]
  ghostaudio seek|vol|rate|sleep [--zone ID] <value>
  ghostaudio subscribe <feed-url>            Follow a podcast RSS feed in the daemon
  ghostaudio import-opml <file.opml>         Import podcast subscriptions from any OPML file
  ghostaudio sync-apple-podcasts             One-shot read-only export & import from macOS Apple Podcasts
  ghostaudio stage-yt <youtube-url>          Stage YouTube metadata and captions for review
  ghostaudio fetch-yt <youtube-url>          Download native M4A audio, chapters, and captions
  ghostaudio fetch-episode <enclosure-url>   Download podcast episode audio and optional transcript
  ghostaudio transcribe [--force] <media-id> Transcribe via Gemini Transcribe 1
  ghostaudio doctor                          Verify media roots and optional integrations
`)
}
