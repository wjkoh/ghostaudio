package mcpserver

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/wjkoh/ghostaudio/internal/api"
	"github.com/wjkoh/ghostaudio/internal/codec"
	"github.com/wjkoh/ghostaudio/internal/player/darwin"
	"github.com/wjkoh/ghostaudio/internal/podcasts/itunes"
	"github.com/wjkoh/ghostaudio/internal/podcasts/rss"
	"github.com/wjkoh/ghostaudio/internal/store"
	"github.com/wjkoh/ghostaudio/internal/transcribe"
)

const (
	MaxInlineClipSec   = 60.0
	MaxInlineClipBytes = 4 * 1024 * 1024
)

// CatalogReader is the consumer-defined read-only catalog interface required by MCP tools.
type CatalogReader interface {
	Get(id string) (api.MediaItem, bool)
	Search(query, sourceType string, sonosOnly bool, limit int) []api.MediaItem
}

// TranscriptStore is the consumer-defined read-only store interface required by MCP tools.
type TranscriptStore interface {
	GetBookmark(mediaID string) (float64, bool, error)
	RecentEpisodes(limit int) ([]store.Episode, error)
	SearchTranscripts(query, mediaID string, limit int) ([]store.TranscriptMatch, error)
	TranscriptWindow(mediaID string, centerSec, windowSec float64) ([]transcribe.Segment, error)
}

// Provider supplies live daemon state, read-only catalog/store interfaces, and
// clip registration to the strictly read-only Streamable HTTP MCP server.
type Provider interface {
	CatalogReader() CatalogReader
	TranscriptStore() TranscriptStore
	ZoneStatuses(ctx context.Context) []api.ZoneStatus
	ClipsDir() string
	RegisterClipStream(clipID, clipPath string) (string, error)
}

type EmptyInput struct{}

type SearchLibraryInput struct {
	Query      string `json:"query,omitempty" jsonschema:"optional search query matching title, artist, album, or filename"`
	SourceType string `json:"source_type,omitempty" jsonschema:"optional filter: music, master, audiobook, podcast, or youtube"`
	SonosOnly  bool   `json:"sonos_only,omitempty" jsonschema:"when true, return only Sonos S2 compatible tracks"`
	Limit      int    `json:"limit,omitempty" jsonschema:"maximum results to return (default 25)"`
}

type GetMediaDetailsInput struct {
	MediaID string `json:"media_id" jsonschema:"catalog media_id returned by search_library"`
}

type RecentPodcastsInput struct {
	Limit int `json:"limit,omitempty" jsonschema:"maximum recent episodes to return (default 20)"`
}

type SearchPodcastsInput struct {
	Query string `json:"query" jsonschema:"podcast show search query"`
	Limit int    `json:"limit,omitempty" jsonschema:"maximum results (default 10)"`
}

type ListEpisodesInput struct {
	FeedURL string `json:"feed_url" jsonschema:"RSS feed URL returned by search_podcasts"`
	Limit   int    `json:"limit,omitempty" jsonschema:"maximum recent episodes (default 20)"`
}

type SearchTranscriptsInput struct {
	Query   string `json:"query" jsonschema:"English or Korean/CJK transcript search query"`
	MediaID string `json:"media_id,omitempty" jsonschema:"optional media_id filter"`
	Limit   int    `json:"limit,omitempty" jsonschema:"maximum matches (default 20)"`
}

type TranscriptContextInput struct {
	MediaID   string  `json:"media_id,omitempty" jsonschema:"catalog media_id (defaults to active media on zone_id)"`
	ZoneID    string  `json:"zone_id,omitempty" jsonschema:"optional zone_id to read active playhead from"`
	CenterSec float64 `json:"center_sec,omitempty" jsonschema:"center timestamp in seconds"`
	WindowSec float64 `json:"window_sec,omitempty" jsonschema:"half-window radius in seconds (default 60)"`
}

type ExtractClipInput struct {
	MediaID       string  `json:"media_id" jsonschema:"catalog media_id to slice"`
	StartSec      float64 `json:"start_sec" jsonschema:"clip start offset in seconds"`
	EndSec        float64 `json:"end_sec" jsonschema:"clip end offset in seconds"`
	Format        string  `json:"format,omitempty" jsonschema:"output format: m4a (default) or wav"`
	IncludeInline bool    `json:"include_inline,omitempty" jsonschema:"include inline MCP AudioContent block (capped at 60s and 4 MB)"`
}

type ExtractClipByTranscriptInput struct {
	Query         string  `json:"query" jsonschema:"transcript search query to locate the clip range"`
	MediaID       string  `json:"media_id,omitempty" jsonschema:"optional media_id filter"`
	PadSec        float64 `json:"pad_sec,omitempty" jsonschema:"padding seconds added before and after matched segment (default 2)"`
	Format        string  `json:"format,omitempty" jsonschema:"output format: m4a (default) or wav"`
	IncludeInline bool    `json:"include_inline,omitempty" jsonschema:"include inline MCP AudioContent block (capped at 60s and 4 MB)"`
}

type ExtractClipOutput struct {
	ClipPath    string  `json:"clip_path"`
	StreamURL   string  `json:"stream_url,omitempty"`
	Format      string  `json:"format"`
	StartSec    float64 `json:"start_sec"`
	EndSec      float64 `json:"end_sec"`
	DurationSec float64 `json:"duration_sec"`
	SizeBytes   int64   `json:"size_bytes"`
	MatchedText string  `json:"matched_text,omitempty"`
	Speaker     string  `json:"speaker,omitempty"`
}

// NewHandler constructs the strictly read-only Streamable HTTP MCP handler.
func NewHandler(version string, provider Provider) http.Handler {
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "ghostaudio",
		Version: version,
	}, nil)

	itunesClient := itunes.NewClient()

	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_status",
		Description: "Return live playback status across all discovered macOS CoreAudio and Sonos zones.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ EmptyInput) (*mcp.CallToolResult, map[string]any, error) {
		return nil, map[string]any{"zones": provider.ZoneStatuses(ctx)}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_zones",
		Description: "List available macOS CoreAudio output devices and discovered Sonos S2 zones.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ EmptyInput) (*mcp.CallToolResult, map[string]any, error) {
		return nil, map[string]any{
			"zones":          provider.ZoneStatuses(ctx),
			"darwin_devices": darwin.ListOutputDevices(),
		}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "search_library",
		Description: "Search cataloged local FLAC music, hi-res masters, M4B audiobooks, podcasts, and YouTube audio tracks.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in SearchLibraryInput) (*mcp.CallToolResult, map[string]any, error) {
		items := provider.CatalogReader().Search(in.Query, in.SourceType, in.SonosOnly, in.Limit)
		return nil, map[string]any{"count": len(items), "items": items}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_media_details",
		Description: "Return full metadata, codec profile, chapter list, bookmark, and transcript status for one media_id.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in GetMediaDetailsInput) (*mcp.CallToolResult, api.MediaItem, error) {
		item, ok := provider.CatalogReader().Get(in.MediaID)
		if !ok {
			return nil, api.MediaItem{}, fmt.Errorf("media_id %q not found", in.MediaID)
		}
		if st := provider.TranscriptStore(); st != nil {
			if pos, ok, err := st.GetBookmark(item.ID); err == nil && ok {
				item.BookmarkSec = pos
			}
		}
		return nil, item, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_recent_podcasts",
		Description: "Return recently played or in-progress podcast episodes tracked by GhostAudio.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in RecentPodcastsInput) (*mcp.CallToolResult, map[string]any, error) {
		st := provider.TranscriptStore()
		if st == nil {
			return nil, map[string]any{"count": 0, "episodes": []store.Episode{}}, nil
		}
		eps, err := st.RecentEpisodes(in.Limit)
		if err != nil {
			return nil, nil, err
		}
		return nil, map[string]any{"count": len(eps), "episodes": eps}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "search_podcasts",
		Description: "Search Apple Podcasts directory for shows and RSS feed URLs.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in SearchPodcastsInput) (*mcp.CallToolResult, map[string]any, error) {
		shows, err := itunesClient.SearchPodcasts(ctx, in.Query, in.Limit)
		if err != nil {
			return nil, nil, err
		}
		return nil, map[string]any{"count": len(shows), "shows": shows}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_episodes",
		Description: "Parse a live podcast RSS feed and return recent episodes including Podcasting 2.0 transcript URLs.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ListEpisodesInput) (*mcp.CallToolResult, rss.Channel, error) {
		ch, err := rss.FetchFeed(ctx, nil, in.FeedURL, in.Limit)
		if err != nil {
			return nil, rss.Channel{}, err
		}
		return nil, ch, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "search_transcripts",
		Description: "Search indexed transcripts across podcasts, YouTube audio, and audiobooks using bilingual unicode61 and trigram FTS5.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in SearchTranscriptsInput) (*mcp.CallToolResult, map[string]any, error) {
		st := provider.TranscriptStore()
		if st == nil {
			return nil, map[string]any{"count": 0, "matches": []store.TranscriptMatch{}}, nil
		}
		matches, err := st.SearchTranscripts(in.Query, in.MediaID, in.Limit)
		if err != nil {
			return nil, nil, err
		}
		return nil, map[string]any{"count": len(matches), "matches": matches}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_transcript_context",
		Description: "Fetch a narrow timestamped transcript window around center_sec or an active zone playhead.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in TranscriptContextInput) (*mcp.CallToolResult, map[string]any, error) {
		st := provider.TranscriptStore()
		if st == nil {
			return nil, nil, fmt.Errorf("transcript store not initialized")
		}
		mediaID := in.MediaID
		centerSec := in.CenterSec
		var zoneTitle, zoneChapter string
		if in.ZoneID != "" && (mediaID == "" || centerSec == 0) {
			for _, z := range provider.ZoneStatuses(ctx) {
				if strings.EqualFold(z.ZoneID, in.ZoneID) {
					if mediaID == "" {
						mediaID = z.MediaID
					}
					if centerSec == 0 {
						centerSec = z.PositionSec
					}
					zoneTitle = z.Title
					zoneChapter = z.Chapter
					break
				}
			}
		}
		if mediaID == "" {
			return nil, nil, fmt.Errorf("provide media_id or an active zone_id")
		}
		if item, ok := provider.CatalogReader().Get(mediaID); ok {
			if zoneTitle == "" {
				zoneTitle = item.Title
			}
			if zoneChapter == "" {
				for _, ch := range item.Chapters {
					if centerSec >= ch.StartSec && (ch.EndSec <= ch.StartSec || centerSec < ch.EndSec) {
						zoneChapter = ch.Title
						break
					}
				}
			}
		}
		winSec := in.WindowSec
		if winSec <= 0 {
			winSec = 60
		}
		segs, err := st.TranscriptWindow(mediaID, centerSec, winSec)
		if err != nil {
			return nil, nil, err
		}
		resp := map[string]any{
			"media_id":   mediaID,
			"center_sec": centerSec,
			"window_sec": winSec,
			"segments":   segs,
		}
		if zoneTitle != "" {
			resp["title"] = zoneTitle
		}
		if zoneChapter != "" {
			resp["chapter"] = zoneChapter
		}
		return nil, resp, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "extract_clip",
		Description: "Slice an exact [start_sec, end_sec] audio clip natively via macOS AudioToolbox and return the local file path plus optional capped AudioContent.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in ExtractClipInput) (*mcp.CallToolResult, ExtractClipOutput, error) {
		return sliceAndReturnClip(provider, in.MediaID, in.StartSec, in.EndSec, in.Format, in.IncludeInline, "", "")
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "extract_clip_by_transcript",
		Description: "Search bilingual FTS5 transcripts for query, snap to segment bounds with optional padding, and slice the matching audio clip natively.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in ExtractClipByTranscriptInput) (*mcp.CallToolResult, ExtractClipOutput, error) {
		st := provider.TranscriptStore()
		if st == nil {
			return nil, ExtractClipOutput{}, fmt.Errorf("transcript store not initialized")
		}
		matches, err := st.SearchTranscripts(in.Query, in.MediaID, 1)
		if err != nil {
			return nil, ExtractClipOutput{}, err
		}
		if len(matches) == 0 {
			return nil, ExtractClipOutput{}, fmt.Errorf("no transcript match for query %q", in.Query)
		}
		m := matches[0]
		item, ok := provider.CatalogReader().Get(m.MediaID)
		if !ok {
			return nil, ExtractClipOutput{}, fmt.Errorf("matched media_id %q is not in local catalog", m.MediaID)
		}
		pad := in.PadSec
		if pad <= 0 {
			pad = 2.0
		}
		start := m.StartSec - pad
		if start < 0 {
			start = 0
		}
		end := m.EndSec + pad
		if item.DurationSec > 0 && end > item.DurationSec {
			end = item.DurationSec
		}
		if end <= start {
			end = start + 1.0
		}
		return sliceAndReturnClip(provider, m.MediaID, start, end, in.Format, in.IncludeInline, m.Text, m.Speaker)
	})

	return mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
		return server
	}, nil)
}

func sliceAndReturnClip(provider Provider, mediaID string, startSec, endSec float64, format string, includeInline bool, matchedText, speaker string) (*mcp.CallToolResult, ExtractClipOutput, error) {
	item, ok := provider.CatalogReader().Get(mediaID)
	if !ok {
		return nil, ExtractClipOutput{}, fmt.Errorf("media_id %q not found", mediaID)
	}
	if endSec <= startSec || startSec < 0 {
		return nil, ExtractClipOutput{}, fmt.Errorf("invalid clip range [%.2f, %.2f]", startSec, endSec)
	}
	dur := endSec - startSec
	if includeInline && dur > MaxInlineClipSec {
		return nil, ExtractClipOutput{}, fmt.Errorf("inline AudioContent capped at %.0fs (requested %.1fs); omit include_inline to receive the local file path", MaxInlineClipSec, dur)
	}

	fmtNorm := strings.ToLower(strings.TrimSpace(format))
	if fmtNorm == "" {
		fmtNorm = "m4a"
	}
	if fmtNorm != "m4a" && fmtNorm != "wav" {
		return nil, ExtractClipOutput{}, fmt.Errorf("unsupported format %q (supported: m4a, wav)", fmtNorm)
	}

	clipsDir := provider.ClipsDir()
	if err := os.MkdirAll(clipsDir, 0o700); err != nil {
		return nil, ExtractClipOutput{}, err
	}
	clipID := fmt.Sprintf("%s-%d-%d", item.ID, int(startSec*1000), int(endSec*1000))
	outPath := filepath.Join(clipsDir, clipID+"."+fmtNorm)
	if err := codec.Default().SliceClip(item.Path, outPath, startSec, endSec); err != nil {
		return nil, ExtractClipOutput{}, err
	}
	stat, err := os.Stat(outPath)
	if err != nil {
		return nil, ExtractClipOutput{}, err
	}

	streamURL, _ := provider.RegisterClipStream(clipID, outPath)
	out := ExtractClipOutput{
		ClipPath:    outPath,
		StreamURL:   streamURL,
		Format:      fmtNorm,
		StartSec:    startSec,
		EndSec:      endSec,
		DurationSec: dur,
		SizeBytes:   stat.Size(),
		MatchedText: matchedText,
		Speaker:     speaker,
	}

	if !includeInline {
		return nil, out, nil
	}
	if stat.Size() > MaxInlineClipBytes {
		return nil, ExtractClipOutput{}, fmt.Errorf("inline AudioContent size %d exceeds %d byte cap; omit include_inline to use clip_path %s", stat.Size(), MaxInlineClipBytes, outPath)
	}
	data, err := os.ReadFile(outPath)
	if err != nil {
		return nil, ExtractClipOutput{}, err
	}
	mime := "audio/mp4"
	if fmtNorm == "wav" {
		mime = "audio/wav"
	}
	res := &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: fmt.Sprintf("Saved clip to %s (%.1fs, %d bytes)", outPath, dur, stat.Size())},
			&mcp.AudioContent{Data: data, MIMEType: mime},
		},
	}
	return res, out, nil
}
