package rss

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseFeedWithPodcast20TranscriptAndVTT(t *testing.T) {
	xmlFeed := `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd" xmlns:podcast="https://podcastindex.org/namespace/1.0">
  <channel>
    <title>Builder Radio</title>
    <itunes:author>Alice Smith</itunes:author>
    <item>
      <guid>ep-42</guid>
      <title>Episode 42: Distributed Audio</title>
      <itunes:duration>01:02:03</itunes:duration>
      <enclosure url="https://example.com/ep42.mp3" type="audio/mpeg"/>
      <podcast:transcript url="https://example.com/ep42.txt" type="text/plain"/>
      <podcast:transcript url="https://example.com/ep42.vtt" type="text/vtt"/>
    </item>
    <item>
      <title>Episode 41: No GUID</title>
      <itunes:duration>15:30</itunes:duration>
      <enclosure url="https://example.com/ep41.mp3" type="audio/mpeg"/>
    </item>
    <item>
      <guid>ep-40</guid>
      <title>Episode 40: Seconds</title>
      <itunes:duration>900</itunes:duration>
      <enclosure url="https://example.com/ep40.mp3" type="audio/mpeg"/>
    </item>
  </channel>
</rss>`

	ch, err := ParseFeed(strings.NewReader(xmlFeed), "https://example.com/feed.xml", 10)
	if err != nil {
		t.Fatalf("ParseFeed failed: %v", err)
	}
	if ch.Title != "Builder Radio" || len(ch.Episodes) != 3 {
		t.Fatalf("unexpected channel: %+v", ch)
	}
	ep := ch.Episodes[0]
	if ep.DurationSec != 3723 || ep.TranscriptURL != "https://example.com/ep42.vtt" {
		t.Fatalf("unexpected episode 0: %+v", ep)
	}
	if ch.Episodes[1].GUID != "https://example.com/ep41.mp3" || ch.Episodes[1].DurationSec != 930 {
		t.Fatalf("unexpected episode 1: %+v", ch.Episodes[1])
	}
	if ch.Episodes[2].DurationSec != 900 {
		t.Fatalf("unexpected episode 2 duration: %v", ch.Episodes[2].DurationSec)
	}

	// Limit truncation.
	limited, err := ParseFeed(strings.NewReader(xmlFeed), "https://example.com/feed.xml", 1)
	if err != nil || len(limited.Episodes) != 1 {
		t.Fatalf("expected limit 1, got %d (err=%v)", len(limited.Episodes), err)
	}

	// Duration edge cases.
	if ParseDuration("") != 0 || ParseDuration("1:2:3:4") != 0 {
		t.Fatalf("unexpected ParseDuration edge cases")
	}

	// VTT + SRT (comma decimals and MM:SS.mmm).
	vtt := "\ufeffWEBVTT\n\n00:01.500 --> 00:04.250\n<v Host>Welcome to Builder Radio.</v>\n\n00:01:00,000 --> 00:01:05,500\nToday we explore CoreAudio ring buffers."
	segs := ParseVTTOrSRT(vtt)
	if len(segs) != 2 || segs[0].StartSec != 1.5 || segs[0].Text != "Welcome to Builder Radio." || segs[1].StartSec != 60.0 || segs[1].EndSec != 65.5 {
		t.Fatalf("unexpected VTT/SRT segments: %+v", segs)
	}

	// FetchFeed HTTP 200 and HTTP 500.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bad" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(xmlFeed))
	}))
	defer srv.Close()

	fetched, err := FetchFeed(context.Background(), srv.Client(), srv.URL+"/feed.xml", 2)
	if err != nil || len(fetched.Episodes) != 2 {
		t.Fatalf("FetchFeed = (%d eps, %v), want 2", len(fetched.Episodes), err)
	}
	if _, err := FetchFeed(context.Background(), srv.Client(), srv.URL+"/bad", 2); err == nil {
		t.Fatalf("expected error for HTTP 500 feed")
	}
}
