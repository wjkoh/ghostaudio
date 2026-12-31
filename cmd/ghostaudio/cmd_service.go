package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/wjkoh/ghostaudio/internal/config"
	"github.com/wjkoh/ghostaudio/internal/daemon"
	"github.com/wjkoh/ghostaudio/internal/tui"
)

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
