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
	Enabled   bool `yaml:"enabled" json:"enabled"`
	StartHour int  `yaml:"start_hour" json:"start_hour"` // 0-23 inclusive
	EndHour   int  `yaml:"end_hour" json:"end_hour"`     // 0-23 exclusive
}

// ZonePolicy enforces optional user-configured per-room acoustic guardrails.
type ZonePolicy struct {
	MaxVolume             int        `yaml:"max_volume" json:"max_volume"`
	DefaultSleepTimerMins int        `yaml:"default_sleep_timer_mins,omitempty" json:"default_sleep_timer_mins,omitempty"`
	QuietHours            QuietHours `yaml:"quiet_hours,omitempty" json:"quiet_hours,omitempty"`
}

// Config holds runtime paths, network bindings, consent flags, and guardrails.
type Config struct {
	ControlAddr             string                `yaml:"control_addr" json:"control_addr"`
	MediaAddr               string                `yaml:"media_addr" json:"media_addr"`
	SonosEnabled            bool                  `yaml:"sonos_enabled" json:"sonos_enabled"`
	SonosHosts              []string              `yaml:"sonos_hosts,omitempty" json:"sonos_hosts,omitempty"`
	ApplePodcastsSync       bool                  `yaml:"apple_podcasts_sync" json:"apple_podcasts_sync"`
	StateDir                string                `yaml:"state_dir" json:"state_dir"`
	HelpersBinDir           string                `yaml:"helpers_bin_dir,omitempty" json:"helpers_bin_dir,omitempty"`
	LibraryRoots            []string              `yaml:"library_roots" json:"library_roots"`
	MastersRoots            []string              `yaml:"masters_roots,omitempty" json:"masters_roots,omitempty"`
	ExcludedRoots           []string              `yaml:"excluded_roots,omitempty" json:"excluded_roots,omitempty"`
	AutoTranscribeSources   []string              `yaml:"auto_transcribe_sources" json:"auto_transcribe_sources"`
	GeminiKeyFile           string                `yaml:"gemini_key_file,omitempty" json:"gemini_key_file,omitempty"`
	TranscribeCommand       string                `yaml:"transcribe_command,omitempty" json:"transcribe_command,omitempty"`
	MaxTranscribeMinsPerDay int                   `yaml:"max_transcribe_minutes_per_day" json:"max_transcribe_minutes_per_day"`
	ZonePolicies            map[string]ZonePolicy `yaml:"zone_policies,omitempty" json:"zone_policies,omitempty"`
}

// DefaultConfigPath returns ~/.config/ghostaudio/config.yaml.
func DefaultConfigPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "ghostaudio", "config.yaml")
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
