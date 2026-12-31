package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestIsExcludedPath(t *testing.T) {
	cfg := Default()
	cfg.ExcludedRoots = []string{"/Users/alice/PrivateRecordings"}
	cases := []struct {
		path string
		want bool
	}{
		{"/Users/alice/PrivateRecordings", true},
		{"/Users/alice/PrivateRecordings/work/memo.m4a", true},
		{"/Users/alice/Music/album/01.flac", false},
		{"/Users/alice/PrivateRecordingsBackup/test.m4a", false},
	}
	for _, tc := range cases {
		if got := cfg.IsExcludedPath(tc.path); got != tc.want {
			t.Errorf("IsExcludedPath(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestAutoTranscribeConsentDefaults(t *testing.T) {
	cfg := Default()
	if !cfg.AllowsAutoTranscribe("podcast") || !cfg.AllowsAutoTranscribe("youtube") || !cfg.AllowsAutoTranscribe("audiobook") {
		t.Fatalf("expected spoken-word podcast, youtube, and audiobook sources to be allowed by default")
	}
	if cfg.AllowsAutoTranscribe("music") || cfg.AllowsAutoTranscribe("master") {
		t.Fatalf("expected local music files to require explicit transcription opt-in")
	}
}

func TestValidateVolumeAndQuietHours(t *testing.T) {
	cfg := Default()
	cfg.ZonePolicies["bedroom"] = ZonePolicy{
		MaxVolume: 45,
		QuietHours: QuietHours{
			Enabled:   true,
			StartHour: 23,
			EndHour:   7,
		},
	}

	if err := cfg.ValidateVolume("bedroom", 30); err != nil {
		t.Fatalf("unexpected error for volume 30: %v", err)
	}
	if err := cfg.ValidateVolume("bedroom", 50); err == nil {
		t.Fatalf("expected error exceeding bedroom max volume 45")
	}
	if err := cfg.ValidateVolume("office", 101); err == nil {
		t.Fatalf("expected error for volume > 100")
	}

	for _, h := range []int{23, 0, 3, 6} {
		if !cfg.InQuietHours("bedroom", h) {
			t.Errorf("expected hour %d to be in bedroom quiet hours", h)
		}
	}
	for _, h := range []int{7, 12, 22} {
		if cfg.InQuietHours("bedroom", h) {
			t.Errorf("expected hour %d not to be in bedroom quiet hours", h)
		}
	}
}

func TestResolveHelperFallsBackToBundledHelpersDir(t *testing.T) {
	tmp := t.TempDir()
	fakeTool := filepath.Join(tmp, "ghostaudio-fake-helper")
	if err := os.WriteFile(fakeTool, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := Default()
	cfg.HelpersBinDir = tmp

	got, err := cfg.ResolveHelper("ghostaudio-fake-helper")
	if err != nil {
		t.Fatalf("ResolveHelper fallback error: %v", err)
	}
	if got != fakeTool {
		t.Fatalf("ResolveHelper = %q, want %q", got, fakeTool)
	}
	if _, err := cfg.ResolveHelper("ghostaudio-definitely-missing-binary"); err == nil {
		t.Fatalf("expected error for missing helper")
	}
}

func TestResolveGeminiAPIKeyPrecedence(t *testing.T) {
	tmp := t.TempDir()
	keyFile := filepath.Join(tmp, "gemini.key")
	if err := os.WriteFile(keyFile, []byte("file-secret-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := Default()
	cfg.GeminiKeyFile = keyFile

	t.Setenv("GEMINI_API_KEY", "")
	key, src, err := cfg.ResolveGeminiAPIKey()
	if err != nil || key != "file-secret-key" || src != keyFile {
		t.Fatalf("file fallback = (%q, %q, %v), want file-secret-key", key, src, err)
	}

	t.Setenv("GEMINI_API_KEY", "env-secret-key")
	key, src, err = cfg.ResolveGeminiAPIKey()
	if err != nil || key != "env-secret-key" || src != "env:GEMINI_API_KEY" {
		t.Fatalf("env precedence = (%q, %q, %v), want env-secret-key", key, src, err)
	}

	t.Setenv("GEMINI_API_KEY", "")
	cfg.GeminiKeyFile = ""
	if _, _, err := cfg.ResolveGeminiAPIKey(); err == nil {
		t.Fatalf("expected error when neither env var nor key file is configured")
	}
}

func TestQuietHoursDaytimeAndFullDay(t *testing.T) {
	cfg := Default()
	cfg.ZonePolicies["office"] = ZonePolicy{
		QuietHours: QuietHours{Enabled: true, StartHour: 9, EndHour: 17},
	}
	cfg.ZonePolicies["silent"] = ZonePolicy{
		QuietHours: QuietHours{Enabled: true, StartHour: 0, EndHour: 0},
	}
	if !cfg.InQuietHours("office", 12) || cfg.InQuietHours("office", 18) {
		t.Fatalf("unexpected daytime quiet hours evaluation")
	}
	if !cfg.InQuietHours("silent", 14) {
		t.Fatalf("start == end should treat all 24 hours as quiet")
	}
	if err := cfg.ValidateVolume("office", -1); err == nil {
		t.Fatalf("expected error for negative volume")
	}
}

func TestLoadOrDefaultAndWriteDefaultConfig(t *testing.T) {
	tmp := t.TempDir()
	missing := filepath.Join(tmp, "does-not-exist.yaml")
	cfg, err := LoadOrDefault(missing)
	if err != nil || cfg.ControlAddr != DefaultControlAddr {
		t.Fatalf("LoadOrDefault missing = (%+v, %v)", cfg, err)
	}
	if cfgEmpty, err := LoadOrDefault(""); err != nil || cfgEmpty.ControlAddr != DefaultControlAddr {
		t.Fatalf("LoadOrDefault empty = (%+v, %v)", cfgEmpty, err)
	}

	cfgPath := filepath.Join(tmp, "sub", "config.yaml")
	if err := WriteDefaultConfig(cfgPath, false); err != nil {
		t.Fatalf("WriteDefaultConfig create: %v", err)
	}
	if err := WriteDefaultConfig(cfgPath, false); err == nil {
		t.Fatalf("expected error when overwriting without force")
	}
	if err := WriteDefaultConfig(cfgPath, true); err != nil {
		t.Fatalf("WriteDefaultConfig overwrite: %v", err)
	}

	loaded, err := LoadOrDefault(cfgPath)
	if err != nil || !loaded.AllowsAutoTranscribe("audiobook") {
		t.Fatalf("LoadOrDefault round-trip = (%+v, %v)", loaded, err)
	}

	badPath := filepath.Join(tmp, "bad.yaml")
	_ = os.WriteFile(badPath, []byte(":::not-valid-yaml:::\n\t["), 0o600)
	if _, err := LoadOrDefault(badPath); err == nil {
		t.Fatalf("expected error for malformed YAML")
	}
}
