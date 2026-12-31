package config

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	DefaultControlAddr             = "127.0.0.1:7440"
	DefaultMediaPort               = 7441
	DefaultMaxTranscribeMinsPerDay = 240
)

// QuietHours defines a daily window during which playback to a zone is blocked
// unless explicitly forced.
type QuietHours struct {
	Enabled   bool
	StartHour int // 0-23 inclusive
	EndHour   int // 0-23 exclusive
}

// ZonePolicy enforces optional user-configured per-room acoustic guardrails.
type ZonePolicy struct {
	MaxVolume             int
	DefaultSleepTimerMins int
	QuietHours            QuietHours
}

// Config holds runtime paths, network bindings, consent flags, and guardrails.
type Config struct {
	ControlAddr             string
	MediaAddr               string
	SonosEnabled            bool
	ApplePodcastsSync       bool
	StateDir                string
	HelpersBinDir           string
	LibraryRoots            []string
	MastersRoots            []string
	ExcludedRoots           []string
	AutoTranscribeSources   []string
	GeminiKeyFile           string
	MaxTranscribeMinsPerDay int
	ZonePolicies            map[string]ZonePolicy
}

// Default returns safe generic macOS defaults with zero personal paths,
// zero hardcoded room names, and opt-in cloud transcription for public media only.
func Default() Config {
	home, _ := os.UserHomeDir()
	stateDir := filepath.Join(home, ".local", "state", "ghostaudio")
	return Config{
		ControlAddr:             DefaultControlAddr,
		MediaAddr:               fmt.Sprintf("0.0.0.0:%d", DefaultMediaPort),
		SonosEnabled:            true,
		ApplePodcastsSync:       false,
		StateDir:                stateDir,
		HelpersBinDir:           filepath.Join(stateDir, "nix-helpers", "bin"),
		LibraryRoots:            []string{filepath.Join(home, "Music")},
		MastersRoots:            nil,
		ExcludedRoots:           nil,
		AutoTranscribeSources:   []string{"podcast", "youtube"},
		GeminiKeyFile:           "",
		MaxTranscribeMinsPerDay: DefaultMaxTranscribeMinsPerDay,
		ZonePolicies: map[string]ZonePolicy{
			"mac-local": {
				MaxVolume: 90,
			},
		},
	}
}

// IsExcludedPath returns true when path falls inside any user-configured excluded directory.
func (c Config) IsExcludedPath(path string) bool {
	cleanPath := filepath.Clean(path)
	for _, root := range c.ExcludedRoots {
		if root == "" {
			continue
		}
		cleanRoot := filepath.Clean(root)
		if cleanPath == cleanRoot || strings.HasPrefix(cleanPath, cleanRoot+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// AllowsAutoTranscribe reports whether sourceType is permitted to upload to
// cloud transcription automatically without explicit per-file user consent.
func (c Config) AllowsAutoTranscribe(sourceType string) bool {
	target := strings.ToLower(strings.TrimSpace(sourceType))
	for _, allowed := range c.AutoTranscribeSources {
		if strings.ToLower(strings.TrimSpace(allowed)) == target {
			return true
		}
	}
	return false
}

// ValidateVolume enforces the configured volume cap for a zone.
func (c Config) ValidateVolume(zone string, volume int) error {
	if volume < 0 || volume > 100 {
		return fmt.Errorf("volume %d out of range [0, 100]", volume)
	}
	if policy, ok := c.ZonePolicies[strings.ToLower(zone)]; ok && policy.MaxVolume > 0 {
		if volume > policy.MaxVolume {
			return fmt.Errorf("volume %d exceeds zone %q cap of %d", volume, zone, policy.MaxVolume)
		}
	}
	return nil
}

// InQuietHours reports whether hour (0-23) falls within the zone quiet window.
func (c Config) InQuietHours(zone string, hour int) bool {
	policy, ok := c.ZonePolicies[strings.ToLower(zone)]
	if !ok || !policy.QuietHours.Enabled {
		return false
	}
	start, end := policy.QuietHours.StartHour, policy.QuietHours.EndHour
	if start == end {
		return true
	}
	if start < end {
		return hour >= start && hour < end
	}
	// Overnight wrap (e.g. 23 -> 7).
	return hour >= start || hour < end
}

// ResolveHelper prefers a user's system PATH first so Nix/Homebrew updates
// stay fresh automatically, falling back to the GC-rooted nix-helpers directory
// when the tool is not installed globally.
func (c Config) ResolveHelper(name string) (string, error) {
	if path, err := exec.LookPath(name); err == nil {
		return path, nil
	}
	if c.HelpersBinDir != "" {
		candidate := filepath.Join(c.HelpersBinDir, name)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return filepath.Clean(candidate), nil
		}
	}
	return "", fmt.Errorf("helper %q not found on PATH or in %s; install it or run 'task install'", name, c.HelpersBinDir)
}

// ResolveGeminiAPIKey loads the Gemini API key from GEMINI_API_KEY first, then
// falls back to GeminiKeyFile if configured.
func (c Config) ResolveGeminiAPIKey() (string, string, error) {
	if v := strings.TrimSpace(os.Getenv("GEMINI_API_KEY")); v != "" {
		return v, "env:GEMINI_API_KEY", nil
	}
	if c.GeminiKeyFile != "" {
		raw, err := os.ReadFile(c.GeminiKeyFile)
		if err != nil {
			return "", "", fmt.Errorf("read gemini key file %s: %w", c.GeminiKeyFile, err)
		}
		if v := strings.TrimSpace(string(raw)); v != "" {
			return v, c.GeminiKeyFile, nil
		}
		return "", "", fmt.Errorf("gemini key file %s is empty", c.GeminiKeyFile)
	}
	return "", "", fmt.Errorf("no Gemini API key configured; set GEMINI_API_KEY or --gemini-key-file")
}
