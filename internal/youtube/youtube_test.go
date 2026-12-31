package youtube

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseInfoJSONAndJSON3(t *testing.T) {
	tmp := t.TempDir()
	infoPath := filepath.Join(tmp, "talk.info.json")
	infoRaw := `{
		"id": "abc123XYZ",
		"title": "CoreAudio Deep Dive",
		"channel": "Systems Talk",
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
	if meta.ID != "abc123XYZ" || len(meta.Chapters) != 2 || meta.Chapters[1].Title != "Lock-Free Ring Buffers" {
		t.Fatalf("unexpected metadata: %+v", meta)
	}

	json3Raw := []byte(`{
		"events": [
			{"tStartMs": 1500, "dDurationMs": 3200, "segs": [{"utf8": "Welcome "}, {"utf8": "to systems audio."}]},
			{"tStartMs": 5000, "dDurationMs": 2500, "segs": [{"utf8": "한국어 자막 테스트"}]}
		]
	}`)
	segs, err := ParseJSON3(json3Raw)
	if err != nil {
		t.Fatalf("ParseJSON3: %v", err)
	}
	if len(segs) != 2 || segs[0].StartSec != 1.5 || segs[0].Text != "Welcome to systems audio." || segs[1].Text != "한국어 자막 테스트" {
		t.Fatalf("unexpected JSON3 segments: %+v", segs)
	}
}
