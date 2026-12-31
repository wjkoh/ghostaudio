package rss

import (
	"bufio"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/wjkoh/ghostaudio/internal/transcribe"
)

// Channel represents a parsed podcast RSS feed and its recent episodes.
type Channel struct {
	Title    string    `json:"title"`
	Author   string    `json:"author,omitempty"`
	FeedURL  string    `json:"feed_url"`
	Episodes []Episode `json:"episodes"`
}

// Episode represents one RSS item including Podcasting 2.0 <podcast:transcript>.
type Episode struct {
	GUID           string  `json:"guid"`
	Title          string  `json:"title"`
	PubDate        string  `json:"pub_date,omitempty"`
	DurationSec    float64 `json:"duration_sec"`
	EnclosureURL   string  `json:"enclosure_url"`
	EnclosureType  string  `json:"enclosure_type,omitempty"`
	TranscriptURL  string  `json:"transcript_url,omitempty"`
	TranscriptType string  `json:"transcript_type,omitempty"`
}

type rssEnvelope struct {
	Channel struct {
		Title  string `xml:"title"`
		Author string `xml:"author"`
		Items  []struct {
			GUID      string `xml:"guid"`
			Title     string `xml:"title"`
			PubDate   string `xml:"pubDate"`
			Duration  string `xml:"duration"`
			Enclosure struct {
				URL  string `xml:"url,attr"`
				Type string `xml:"type,attr"`
			} `xml:"enclosure"`
			Transcripts []struct {
				URL  string `xml:"url,attr"`
				Type string `xml:"type,attr"`
			} `xml:"transcript"`
		} `xml:"item"`
	} `xml:"channel"`
}

// FetchFeed downloads and parses a podcast RSS feed.
func FetchFeed(ctx context.Context, httpClient *http.Client, feedURL string, limit int) (Channel, error) {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, feedURL, nil)
	if err != nil {
		return Channel{}, err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return Channel{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Channel{}, fmt.Errorf("fetch RSS %s HTTP %d", feedURL, resp.StatusCode)
	}
	return ParseFeed(resp.Body, feedURL, limit)
}

// ParseFeed parses RSS XML including Podcasting 2.0 <podcast:transcript> tags.
func ParseFeed(r io.Reader, feedURL string, limit int) (Channel, error) {
	var env rssEnvelope
	if err := xml.NewDecoder(r).Decode(&env); err != nil {
		return Channel{}, fmt.Errorf("parse RSS XML: %w", err)
	}
	if limit <= 0 {
		limit = 30
	}
	ch := Channel{
		Title:   strings.TrimSpace(env.Channel.Title),
		Author:  strings.TrimSpace(env.Channel.Author),
		FeedURL: feedURL,
	}
	for i, it := range env.Channel.Items {
		if i >= limit {
			break
		}
		guid := strings.TrimSpace(it.GUID)
		if guid == "" {
			guid = strings.TrimSpace(it.Enclosure.URL)
		}
		var tURL, tType string
		for _, tr := range it.Transcripts {
			u := strings.TrimSpace(tr.URL)
			tp := strings.ToLower(strings.TrimSpace(tr.Type))
			if u == "" {
				continue
			}
			// Prefer VTT or SRT for clean timestamped parsing.
			if strings.Contains(tp, "vtt") || strings.Contains(tp, "srt") || tURL == "" {
				tURL = u
				tType = tp
				if strings.Contains(tp, "vtt") {
					break
				}
			}
		}
		ch.Episodes = append(ch.Episodes, Episode{
			GUID:           guid,
			Title:          strings.TrimSpace(it.Title),
			PubDate:        strings.TrimSpace(it.PubDate),
			DurationSec:    ParseDuration(it.Duration),
			EnclosureURL:   strings.TrimSpace(it.Enclosure.URL),
			EnclosureType:  strings.TrimSpace(it.Enclosure.Type),
			TranscriptURL:  tURL,
			TranscriptType: tType,
		})
	}
	return ch, nil
}

// ParseDuration parses iTunes duration formats ("3661", "01:01:01", "15:30").
func ParseDuration(raw string) float64 {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	if !strings.Contains(s, ":") {
		v, _ := strconv.ParseFloat(s, 64)
		return v
	}
	parts := strings.Split(s, ":")
	switch len(parts) {
	case 2:
		m, _ := strconv.ParseFloat(parts[0], 64)
		sec, _ := strconv.ParseFloat(parts[1], 64)
		return m*60 + sec
	case 3:
		h, _ := strconv.ParseFloat(parts[0], 64)
		m, _ := strconv.ParseFloat(parts[1], 64)
		sec, _ := strconv.ParseFloat(parts[2], 64)
		return h*3600 + m*60 + sec
	default:
		return 0
	}
}

var cueTimeRe = regexp.MustCompile(`(\d{1,2}:)?\d{2}:\d{2}[.,]\d{3}\s*-->\s*(\d{1,2}:)?\d{2}:\d{2}[.,]\d{3}`)
var htmlTagRe = regexp.MustCompile(`<[^>]+>`)

// ParseVTTOrSRT parses WebVTT or SubRip (.vtt / .srt) transcripts into Segments.
func ParseVTTOrSRT(raw string) []transcribe.Segment {
	sc := bufio.NewScanner(strings.NewReader(raw))
	var out []transcribe.Segment
	var curStart, curEnd float64
	var curLines []string
	inCue := false

	flush := func() {
		if !inCue || len(curLines) == 0 {
			inCue = false
			curLines = nil
			return
		}
		text := strings.TrimSpace(htmlTagRe.ReplaceAllString(strings.Join(curLines, " "), ""))
		if text != "" {
			out = append(out, transcribe.Segment{
				StartSec: curStart,
				EndSec:   curEnd,
				Text:     text,
			})
		}
		inCue = false
		curLines = nil
	}

	for sc.Scan() {
		line := strings.TrimSpace(strings.TrimPrefix(sc.Text(), "\ufeff"))
		if line == "" {
			flush()
			continue
		}
		if cueTimeRe.MatchString(line) {
			flush()
			parts := strings.Split(line, "-->")
			if len(parts) == 2 {
				curStart = parseCueTimestamp(strings.Fields(strings.TrimSpace(parts[0]))[0])
				curEnd = parseCueTimestamp(strings.Fields(strings.TrimSpace(parts[1]))[0])
				inCue = true
			}
			continue
		}
		if inCue {
			curLines = append(curLines, line)
		}
	}
	flush()
	return out
}

func parseCueTimestamp(ts string) float64 {
	ts = strings.ReplaceAll(ts, ",", ".")
	parts := strings.Split(ts, ":")
	switch len(parts) {
	case 2:
		m, _ := strconv.ParseFloat(parts[0], 64)
		s, _ := strconv.ParseFloat(parts[1], 64)
		return m*60 + s
	case 3:
		h, _ := strconv.ParseFloat(parts[0], 64)
		m, _ := strconv.ParseFloat(parts[1], 64)
		s, _ := strconv.ParseFloat(parts[2], 64)
		return h*3600 + m*60 + s
	default:
		return 0
	}
}
