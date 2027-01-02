package store

import (
	"path/filepath"
	"testing"

	"github.com/wjkoh/ghostaudio/internal/api"
	"github.com/wjkoh/ghostaudio/internal/transcribe"
)

func TestBilingualFTS5EnglishKoreanAndLikeFallback(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.sqlite")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open sqlite: %v", err)
	}
	defer st.Close()

	// UpsertMedia with chapters + verify TranscriptStatuses hydration.
	item := api.MediaItem{
		ID:               "media-1",
		SourceType:       "audiobook",
		Path:             "/audio/heart-sutra.m4b",
		Title:            "Heart Sutra",
		Codec:            "aac",
		SampleRateHz:     44100,
		Channels:         2,
		DurationSec:      3600,
		SonosCompatible:  true,
		TranscriptStatus: "none",
		Chapters: []api.Chapter{
			{Index: 1, Title: "Chapter 1", StartSec: 0, EndSec: 150},
			{Index: 2, Title: "Chapter 2", StartSec: 150, EndSec: 700},
		},
	}
	if err := st.UpsertMedia(item); err != nil {
		t.Fatalf("UpsertMedia: %v", err)
	}

	segs := []transcribe.Segment{
		{StartSec: 10.0, EndSec: 18.5, Speaker: "Host", Text: "Today we discuss scaling laws and distributed inference on Apple Silicon."},
		{StartSec: 45.0, EndSec: 54.0, Speaker: "Narrator", Text: "심야낭독회에서 붓다의 가르침을 차분하게 읽어드립니다."},
		{StartSec: 120.0, EndSec: 132.0, Speaker: "Guest", Text: "Memory bandwidth dominates decode latency for local models. 心"},
	}
	if err := st.ReplaceTranscriptSegments("media-1", "gemini", segs); err != nil {
		t.Fatalf("ReplaceTranscriptSegments: %v", err)
	}

	// Re-upserting media item must preserve transcript_status='gemini'.
	if err := st.UpsertMedia(item); err != nil {
		t.Fatalf("UpsertMedia update: %v", err)
	}
	statuses, err := st.TranscriptStatuses()
	if err != nil || statuses["media-1"] != "gemini" {
		t.Fatalf("TranscriptStatuses = (%+v, %v), want media-1=gemini", statuses, err)
	}

	// English unicode61 word match with FTS5 operators stripped safely.
	enHits, err := st.SearchTranscripts(`"scaling" (laws) -+/*`, "", 10)
	if err != nil || len(enHits) != 1 || enHits[0].StartSec != 10.0 {
		t.Fatalf("English search = (%+v, %v), want 1 hit at 10.0s", enHits, err)
	}

	// Multi-word Korean stem+particle query ("붓다 가르침" matching "붓다의 가르침을") via prefix-wildcard BM25.
	koMulti, err := st.SearchTranscripts("붓다 가르침", "", 10)
	if err != nil || len(koMulti) != 1 || koMulti[0].StartSec != 45.0 {
		t.Fatalf("Multi-word Korean prefix search = (%+v, %v), want 1 hit at 45.0s", koMulti, err)
	}

	// Mid-word compound noun ("낭독회" inside "심야낭독회에서") via trigram fallback.
	koMid, err := st.SearchTranscripts("낭독회", "", 10)
	if err != nil || len(koMid) != 1 || koMid[0].StartSec != 45.0 {
		t.Fatalf("Mid-word Korean trigram search = (%+v, %v), want 1 hit at 45.0s", koMid, err)
	}

	// Single-char mid-word LIKE safety net ("낭" inside "심야낭독회에서" -> neither prefix nor 3-char trigram matches).
	likeHits, err := st.SearchTranscripts("낭", "media-1", 10)
	if err != nil || len(likeHits) != 1 || likeHits[0].StartSec != 45.0 {
		t.Fatalf("LIKE safety net search = (%+v, %v), want 1 hit at 45.0s", likeHits, err)
	}

	// Empty query returns nil cleanly.
	if empty, err := st.SearchTranscripts("   ", "", 10); err != nil || len(empty) != 0 {
		t.Fatalf("expected empty query to return 0 hits, got (%+v, %v)", empty, err)
	}

	// Narrow context window around 50s (±15s) returns only the 45-54s segment.
	win, err := st.TranscriptWindow("media-1", 50.0, 15.0)
	if err != nil || len(win) != 1 || win[0].StartSec != 45.0 {
		t.Fatalf("TranscriptWindow = (%+v, %v), want 1 segment", win, err)
	}
}

func TestBookmarksSubscriptionsEpisodesUsageAndInbox(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, ok, err := st.GetBookmark("missing"); err != nil || ok {
		t.Fatalf("expected missing bookmark ok=false, got (%v, %v)", ok, err)
	}
	if err := st.SaveBookmark("m1", 312.5); err != nil {
		t.Fatal(err)
	}
	pos, ok, err := st.GetBookmark("m1")
	if err != nil || !ok || pos != 312.5 {
		t.Fatalf("GetBookmark = (%v, %v, %v), want 312.5", pos, ok, err)
	}

	if err := st.UpsertSubscription(Subscription{FeedURL: "https://example.com/feed.xml", Title: "Tech Talk", Source: "local"}); err != nil {
		t.Fatal(err)
	}
	subs, err := st.ListSubscriptions()
	if err != nil || len(subs) != 1 || subs[0].Title != "Tech Talk" {
		t.Fatalf("ListSubscriptions = (%+v, %v)", subs, err)
	}

	if err := st.UpsertEpisode(Episode{GUID: "ep-1", ShowTitle: "Tech Talk", Title: "Episode 1", PlayheadSec: 420, LastPlayedAt: 1700000100, Source: "apple"}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertEpisode(Episode{GUID: "ep-2", ShowTitle: "Tech Talk", Title: "Episode 2", PlayheadSec: 90, LastPlayedAt: 1700000200, Source: "apple"}); err != nil {
		t.Fatal(err)
	}
	recent, err := st.RecentEpisodes(5)
	if err != nil || len(recent) != 2 || recent[0].GUID != "ep-2" {
		t.Fatalf("RecentEpisodes = (%+v, %v), want ep-2 first", recent, err)
	}

	if mins, err := st.DailyTranscribedMinutes("2099-01-01"); err != nil || mins != 0 {
		t.Fatalf("missing day usage = (%v, %v), want 0", mins, err)
	}
	if err := st.RecordTranscribedMinutes("2026-12-30", 42.5); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordTranscribedMinutes("2026-12-30", 17.5); err != nil {
		t.Fatal(err)
	}
	mins, err := st.DailyTranscribedMinutes("2026-12-30")
	if err != nil || mins != 60.0 {
		t.Fatalf("DailyTranscribedMinutes = (%v, %v), want 60", mins, err)
	}

	if _, err := st.AddInboxRequest("subscribe", "New Show", "https://example.com/new.xml", "recommended"); err != nil {
		t.Fatal(err)
	}
	inbox, err := st.ListInboxRequests("pending")
	if err != nil || len(inbox) != 1 || inbox[0].Title != "New Show" {
		t.Fatalf("ListInboxRequests(pending) = (%+v, %v)", inbox, err)
	}
	allInbox, err := st.ListInboxRequests("")
	if err != nil || len(allInbox) != 1 {
		t.Fatalf("ListInboxRequests(all) = (%+v, %v)", allInbox, err)
	}
}

func TestZoneQueueAndRepeatPersistence(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "queues.sqlite")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	items := []api.QueueItem{
		{MediaID: "m1", Path: "/a/1.flac", Title: "Track 1", Artist: "Artist A", Repeat: 1},
		{MediaID: "m2", Path: "/a/2.flac", Title: "Track 2", Artist: "Artist A", Repeat: 1},
	}
	if err := st.ReplaceZoneQueue("office", items); err != nil {
		t.Fatalf("ReplaceZoneQueue: %v", err)
	}
	if err := st.SetZoneRepeatQueue("office", true); err != nil {
		t.Fatalf("SetZoneRepeatQueue: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer reopened.Close()

	qs, err := reopened.LoadAllZoneQueues()
	if err != nil || len(qs["office"]) != 2 || qs["office"][1].MediaID != "m2" {
		t.Fatalf("LoadAllZoneQueues = (%+v, %v)", qs, err)
	}
	rq, err := reopened.LoadAllZoneRepeatQueue()
	if err != nil || !rq["office"] {
		t.Fatalf("LoadAllZoneRepeatQueue = (%+v, %v)", rq, err)
	}
	if err := reopened.ReplaceZoneQueue("office", nil); err != nil {
		t.Fatalf("clear ReplaceZoneQueue: %v", err)
	}
	qs2, err := reopened.LoadAllZoneQueues()
	if err != nil || len(qs2["office"]) != 0 {
		t.Fatalf("expected empty queue after clear, got %+v", qs2)
	}
}
