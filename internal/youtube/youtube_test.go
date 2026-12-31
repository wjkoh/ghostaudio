package youtube

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/wjkoh/ghostaudio/internal/config"
)

func TestParseInfoJSONAndJSON3(t *testing.T) {
	tmp := t.TempDir()
	infoPath := filepath.Join(tmp, "talk.info.json")
	infoRaw := `{
		"id": "abc123XYZ",
		"title": "CoreAudio Deep Dive",
		"uploader": "Systems Uploader",
		"upload_date": "20261201",
		"webpage_url": "https://www.youtube.com/watch?v=abc123XYZ",
		"duration": 1800,
		"chapters": [
			{"title": "Intro", "start_time": 0, "end_time": 120},
			{"title": "Lock-Free Ring Buffers", "start_time": 120, "end_time": 900}
		]
	}`
	if err := os.WriteFile(infoPath, []byte(infoRaw), 0o644); err != nil {
		t.Fatal(err)
	}

	meta, err := ParseInfoJSON(infoPath)
	if err != nil {
		t.Fatalf("ParseInfoJSON: %v", err)
	}
	if meta.ID != "abc123XYZ" || meta.Channel != "Systems Uploader" || len(meta.Chapters) != 2 || meta.Chapters[1].Title != "Lock-Free Ring Buffers" {
		t.Fatalf("unexpected metadata: %+v", meta)
	}

	if _, err := ParseInfoJSON(filepath.Join(tmp, "missing.json")); err == nil {
		t.Fatalf("expected error for missing info.json")
	}

	json3Raw := []byte(`{
		"events": [
			{"tStartMs": 0, "dDurationMs": 0, "segs": []},
			{"tStartMs": 1500, "dDurationMs": 3200, "segs": [{"utf8": "Welcome "}, {"utf8": "to systems audio."}]},
			{"tStartMs": 5000, "dDurationMs": 0, "segs": [{"utf8": "한국어 자막 테스트"}]}
		]
	}`)
	segs, err := ParseJSON3(json3Raw)
	if err != nil {
		t.Fatalf("ParseJSON3: %v", err)
	}
	if len(segs) != 2 || segs[0].StartSec != 1.5 || segs[0].Text != "Welcome to systems audio." || segs[1].EndSec != 7.0 {
		t.Fatalf("unexpected JSON3 segments: %+v", segs)
	}
	if _, err := ParseJSON3([]byte("{bad-json")); err == nil {
		t.Fatalf("expected error for malformed JSON3")
	}
}

func TestFetchWithMockYtDlpJSON3AndVTTFallback(t *testing.T) {
	// Ensure PATH does not shadow our mock helper binary.
	t.Setenv("PATH", "/usr/bin:/bin")

	makeMockHelper := func(t *testing.T, script string) config.Config {
		t.Helper()
		binDir := t.TempDir()
		tool := filepath.Join(binDir, "yt-dlp")
		if err := os.WriteFile(tool, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
			t.Fatal(err)
		}
		cfg := config.Default()
		cfg.HelpersBinDir = binDir
		return cfg
	}

	// Case 1: JSON3 sidecar + .info.json.
	dest1 := t.TempDir()
	cfg1 := makeMockHelper(t, `
DEST="`+dest1+`"
STEM="$DEST/Channel - Demo [id1]"
printf 'fake-m4a' > "$STEM.m4a"
cat > "$STEM.info.json" <<'JSON'
{"id":"id1","title":"Demo","channel":"Channel","duration":60,"chapters":[{"title":"Intro","start_time":0,"end_time":30}]}
JSON
cat > "$STEM.en.json3" <<'JSON'
{"events":[{"tStartMs":1000,"dDurationMs":2000,"segs":[{"utf8":"Hello JSON3"}]}]}
JSON
printf '%s\n' "$STEM.m4a"
`)
	res1, err := Fetch(context.Background(), cfg1, "https://youtu.be/id1", dest1)
	if err != nil {
		t.Fatalf("Fetch json3: %v", err)
	}
	if res1.Metadata.Title != "Demo" || len(res1.Metadata.Chapters) != 1 || len(res1.Segments) != 1 || res1.Segments[0].Text != "Hello JSON3" {
		t.Fatalf("unexpected Fetch json3 result: %+v", res1)
	}

	// Case 2: VTT fallback when no JSON3 sidecar exists.
	dest2 := t.TempDir()
	cfg2 := makeMockHelper(t, `
DEST="`+dest2+`"
STEM="$DEST/Channel - DemoVTT [id2]"
printf 'fake-m4a' > "$STEM.m4a"
cat > "$STEM.en.vtt" <<'VTT'
WEBVTT

00:00:02.000 --> 00:00:05.000
Hello VTT fallback
VTT
printf '%s\n' "$STEM.m4a"
`)
	res2, err := Fetch(context.Background(), cfg2, "https://youtu.be/id2", dest2)
	if err != nil {
		t.Fatalf("Fetch vtt: %v", err)
	}
	if len(res2.Segments) != 1 || res2.Segments[0].Text != "Hello VTT fallback" {
		t.Fatalf("unexpected Fetch vtt result: %+v", res2)
	}

	// Case 3: yt-dlp failure returns error.
	cfg3 := makeMockHelper(t, `echo "network error" >&2; exit 1`)
	if _, err := Fetch(context.Background(), cfg3, "https://youtu.be/bad", t.TempDir()); err == nil {
		t.Fatalf("expected error when yt-dlp exits non-zero")
	}
}
