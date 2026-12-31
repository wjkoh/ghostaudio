package rss

import (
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
      <podcast:transcript url="https://example.com/ep42.vtt" type="text/vtt"/>
    </item>
  </channel>
</rss>`

	ch, err := ParseFeed(strings.NewReader(xmlFeed), "https://example.com/feed.xml", 10)
	if err != nil {
		t.Fatalf("ParseFeed failed: %v", err)
	}
	if ch.Title != "Builder Radio" || len(ch.Episodes) != 1 {
		t.Fatalf("unexpected channel: %+v", ch)
	}
	ep := ch.Episodes[0]
	if ep.DurationSec != 3723 || ep.TranscriptURL != "https://example.com/ep42.vtt" {
		t.Fatalf("unexpected episode: %+v", ep)
	}

	vtt := `WEBVTT

00:00:01.500 --> 00:00:04.250
<v Host>Welcome to Builder Radio.</v>

00:01:00.000 --> 00:01:05.000
Today we explore CoreAudio ring buffers.`

	segs := ParseVTTOrSRT(vtt)
	if len(segs) != 2 || segs[0].StartSec != 1.5 || segs[0].Text != "Welcome to Builder Radio." || segs[1].StartSec != 60.0 {
		t.Fatalf("unexpected VTT segments: %+v", segs)
	}
}
