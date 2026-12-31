package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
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

	switch os.Args[1] {
	case "version", "--version", "-v":
		fmt.Printf("ghostaudio %s\n", version)
	case "serve":
		if err := runServe(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "ghostaudio serve: %v\n", err)
			os.Exit(1)
		}
	case "status":
		if err := runStatus(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "ghostaudio status: %v\n", err)
			os.Exit(1)
		}
	case "doctor":
		if err := runDoctor(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "ghostaudio doctor: %v\n", err)
			os.Exit(1)
		}
	case "-h", "--help", "help":
		printUsage()
	default:
		fmt.Fprintf(os.Stderr, "ghostaudio: unknown command %q\n\n", os.Args[1])
		printUsage()
		os.Exit(1)
	}
}

func runServe(args []string) error {
	cfg := config.Default()
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.StringVar(&cfg.ControlAddr, "control-addr", cfg.ControlAddr, "loopback control and MCP listen address")
	fs.StringVar(&cfg.MediaAddr, "media-addr", cfg.MediaAddr, "LAN read-only media streamer listen address (only bound when --sonos=true)")
	fs.BoolVar(&cfg.SonosEnabled, "sonos", cfg.SonosEnabled, "enable Sonos S2 LAN discovery and tokenized HTTP media streamer")
	fs.StringVar(&cfg.StateDir, "state-dir", cfg.StateDir, "private chmod 700 state directory")
	fs.StringVar(&cfg.GeminiKeyFile, "gemini-key-file", cfg.GeminiKeyFile, "optional path to Gemini API key file (GEMINI_API_KEY env var takes precedence)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	srv, err := daemon.New(cfg, version)
	if err != nil {
		return err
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

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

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
		fmt.Fprintf(os.Stderr, "ghostaudio %s listening: control=%s media=%s\n", version, cfg.ControlAddr, cfg.MediaAddr)
	} else {
		fmt.Fprintf(os.Stderr, "ghostaudio %s listening: control=%s (mac-only mode, LAN media disabled)\n", version, cfg.ControlAddr)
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

func runStatus(args []string) error {
	cfg := config.Default()
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.StringVar(&cfg.ControlAddr, "control-addr", cfg.ControlAddr, "daemon control address")
	if err := fs.Parse(args); err != nil {
		return err
	}

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get("http://" + cfg.ControlAddr + "/api/v1/status")
	if err != nil {
		return fmt.Errorf("connect to daemon at %s: %w", cfg.ControlAddr, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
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
  ghostaudio version   Print version
  ghostaudio serve     Start loopback control + optional Sonos LAN media daemon
  ghostaudio status    Query active zone status from the running daemon
  ghostaudio doctor    Verify media roots and optional integrations
`)
}
