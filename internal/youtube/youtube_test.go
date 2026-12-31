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

	// Case 4: Two-phase Korean video fetches single original lang "ko" on phase 2.
	dest4 := t.TempDir()
	logFile := filepath.Join(dest4, "args.log")
	cfg4 := makeMockHelper(t, `
printf '%s\n' "$*" >> "`+logFile+`"
DEST="`+dest4+`"
STEM="$DEST/Channel - KoreanTalk [id4]"
case "$*" in
  *--skip-download*)
    cat > "$STEM.ko.json3" <<'JSON'
{"events":[{"tStartMs":500,"dDurationMs":1500,"segs":[{"utf8":"한국어 자막"}]}]}
JSON
    ;;
  *)
    printf 'fake-m4a' > "$STEM.m4a"
    cat > "$STEM.info.json" <<'JSON'
{"id":"id4","title":"KoreanTalk","channel":"Channel","language":"ko","duration":120}
JSON
    printf '%s\n' "$STEM.m4a"
    ;;
esac
`)
	res4, err := Fetch(context.Background(), cfg4, "https://youtu.be/id4", dest4)
	if err != nil {
		t.Fatalf("Fetch two-phase ko: %v", err)
	}
	if len(res4.Segments) != 1 || res4.Segments[0].Text != "한국어 자막" {
		t.Fatalf("unexpected two-phase segments: %+v", res4.Segments)
	}
	argsRaw, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(argsRaw); !containsAll(got, "--sub-langs ko", "--ignore-errors") {
		t.Fatalf("expected single-lang ko subtitle fetch, got args:\n%s", got)
	}

	// Case 5: Phase 2 subtitle HTTP 429 must not fail the audio download.
	dest5 := t.TempDir()
	cfg5 := makeMockHelper(t, `
DEST="`+dest5+`"
STEM="$DEST/Channel - RateLimited [id5]"
case "$*" in
  *--skip-download*)
    echo "ERROR: HTTP Error 429: Too Many Requests" >&2
    exit 1
    ;;
  *)
    printf 'fake-m4a' > "$STEM.m4a"
    cat > "$STEM.info.json" <<'JSON'
{"id":"id5","title":"RateLimited","channel":"Channel","language":"ko","duration":90}
JSON
    printf '%s\n' "$STEM.m4a"
    ;;
esac
`)
	res5, err := Fetch(context.Background(), cfg5, "https://youtu.be/id5", dest5)
	if err != nil {
		t.Fatalf("Fetch should succeed despite subtitle 429: %v", err)
	}
	if res5.AudioPath == "" || res5.Metadata.Title != "RateLimited" || len(res5.Segments) != 0 {
		t.Fatalf("unexpected rate-limited Fetch result: %+v", res5)
	}
}

func TestPreferredSubLang(t *testing.T) {
	tmp := t.TempDir()
	cases := []struct {
		name string
		json string
		want string
	}{
		{"explicit-ko", `{"language":"ko"}`, "ko"},
		{"explicit-en-US", `{"language":"en-US"}`, "en"},
		{"orig-auto-caption", `{"automatic_captions":{"ko-orig":[{}],"en":[{}]}}`, "ko"},
		{"manual-subtitle-ko", `{"subtitles":{"ko":[{}]}}`, "ko"},
		{"fallback-en", `{}`, "en"},
	}
	for _, tc := range cases {
		p := filepath.Join(tmp, tc.name+".info.json")
		if err := os.WriteFile(p, []byte(tc.json), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := preferredSubLang(p); got != tc.want {
			t.Fatalf("%s: preferredSubLang = %q, want %q", tc.name, got, tc.want)
		}
	}
	if got := preferredSubLang(filepath.Join(tmp, "missing.info.json")); got != "en" {
		t.Fatalf("missing info.json: got %q, want en", got)
	}
}

func TestStageAndLoadSubtitleSidecars(t *testing.T) {
	t.Setenv("PATH", "/usr/bin:/bin")
	binDir := t.TempDir()
	stagingRoot := t.TempDir()
	script := `#!/bin/sh
DIR="` + stagingRoot + `/vidStage1"
mkdir -p "$DIR"
case "$*" in
  *--write-subs*)
    cat > "$DIR/vidStage1.ko.json3" <<'JSON'
{"events":[{"tStartMs":0,"dDurationMs":2000,"segs":[{"utf8":"스테이징 검증 테스트"}]}]}
JSON
    ;;
  *)
    cat > "$DIR/vidStage1.info.json" <<'JSON'
{"id":"vidStage1","title":"Macro Briefing","channel":"Analyst","language":"ko","duration":600}
JSON
    printf 'vidStage1\n'
    ;;
esac
`
	if err := os.WriteFile(filepath.Join(binDir, "yt-dlp"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.HelpersBinDir = binDir

	res, err := Stage(context.Background(), cfg, "https://youtu.be/vidStage1", stagingRoot)
	if err != nil {
		t.Fatalf("Stage: %v", err)
	}
	if res.Language != "ko" || res.Metadata.Title != "Macro Briefing" || len(res.Segments) != 1 || res.CharCount == 0 {
		t.Fatalf("unexpected Stage result: %+v", res)
	}
	rawTxt, err := os.ReadFile(res.TranscriptPath)
	if err != nil || string(rawTxt) != "스테이징 검증 테스트" {
		t.Fatalf("unexpected staged transcript.txt: %q err=%v", string(rawTxt), err)
	}

	// LoadSubtitleSidecars discovers sibling .json3 next to audio files.
	audioDir := t.TempDir()
	audioPath := filepath.Join(audioDir, "Talk [vidStage1].m4a")
	_ = os.WriteFile(audioPath, []byte("fake"), 0o644)
	_ = os.WriteFile(filepath.Join(audioDir, "Talk [vidStage1].ko.json3"), []byte(`{"events":[{"tStartMs":1000,"dDurationMs":1500,"segs":[{"utf8":"자동 색인 확인"}]}]}`), 0o644)
	segs := LoadSubtitleSidecars(audioPath)
	if len(segs) != 1 || segs[0].Text != "자동 색인 확인" {
		t.Fatalf("LoadSubtitleSidecars = %+v", segs)
	}
}

func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		if !stringContains(s, sub) {
			return false
		}
	}
	return true
}

func stringContains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
