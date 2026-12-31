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
	if !cfg.AllowsAutoTranscribe("podcast") || !cfg.AllowsAutoTranscribe("youtube") {
		t.Fatalf("expected public podcast and youtube sources to be allowed by default")
	}
	if cfg.AllowsAutoTranscribe("music") || cfg.AllowsAutoTranscribe("audiobook") {
		t.Fatalf("expected local files to require explicit transcription opt-in")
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
}
