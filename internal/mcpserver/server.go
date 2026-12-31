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
	"github.com/wjkoh/ghostaudio/internal/library"
	"github.com/wjkoh/ghostaudio/internal/player/darwin"
)

const (
	MaxInlineClipSec   = 60.0
	MaxInlineClipBytes = 4 * 1024 * 1024
)

// Provider supplies live daemon state and clip registration to the read-only MCP server.
type Provider interface {
	Catalog() *library.Catalog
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

type ExtractClipInput struct {
	MediaID       string  `json:"media_id" jsonschema:"catalog media_id to slice"`
	StartSec      float64 `json:"start_sec" jsonschema:"clip start offset in seconds"`
	EndSec        float64 `json:"end_sec" jsonschema:"clip end offset in seconds"`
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
}

// NewHandler constructs the strictly read-only Streamable HTTP MCP handler.
func NewHandler(version string, provider Provider) http.Handler {
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "ghostaudio",
		Version: version,
	}, nil)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_status",
		Description: "Return live playback status across all discovered macOS CoreAudio and Sonos zones.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ EmptyInput) (*mcp.CallToolResult, map[string]any, error) {
		zones := provider.ZoneStatuses(ctx)
		return nil, map[string]any{"zones": zones}, nil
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
		items := provider.Catalog().Search(in.Query, in.SourceType, in.SonosOnly, in.Limit)
		return nil, map[string]any{
			"count": len(items),
			"items": items,
		}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_media_details",
		Description: "Return full metadata, codec profile, chapter list, bookmark, and transcript status for one media_id.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in GetMediaDetailsInput) (*mcp.CallToolResult, api.MediaItem, error) {
		item, ok := provider.Catalog().Get(in.MediaID)
		if !ok {
			return nil, api.MediaItem{}, fmt.Errorf("media_id %q not found", in.MediaID)
		}
		return nil, item, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "extract_clip",
		Description: "Slice an exact [start_sec, end_sec] audio clip natively via macOS AudioToolbox and return the local file path plus optional capped AudioContent.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in ExtractClipInput) (*mcp.CallToolResult, ExtractClipOutput, error) {
		item, ok := provider.Catalog().Get(in.MediaID)
		if !ok {
			return nil, ExtractClipOutput{}, fmt.Errorf("media_id %q not found", in.MediaID)
		}
		if in.EndSec <= in.StartSec || in.StartSec < 0 {
			return nil, ExtractClipOutput{}, fmt.Errorf("invalid clip range [%.2f, %.2f]", in.StartSec, in.EndSec)
		}
		dur := in.EndSec - in.StartSec
		if in.IncludeInline && dur > MaxInlineClipSec {
			return nil, ExtractClipOutput{}, fmt.Errorf("inline AudioContent capped at %.0fs (requested %.1fs); omit include_inline to receive the local file path", MaxInlineClipSec, dur)
		}

		format := strings.ToLower(strings.TrimSpace(in.Format))
		if format == "" {
			format = "m4a"
		}
		if format != "m4a" && format != "wav" {
			return nil, ExtractClipOutput{}, fmt.Errorf("unsupported format %q (supported: m4a, wav)", format)
		}

		clipsDir := provider.ClipsDir()
		if err := os.MkdirAll(clipsDir, 0o700); err != nil {
			return nil, ExtractClipOutput{}, err
		}
		clipID := fmt.Sprintf("%s-%d-%d", item.ID, int(in.StartSec*1000), int(in.EndSec*1000))
		outPath := filepath.Join(clipsDir, clipID+"."+format)
		if err := darwin.SliceClip(item.Path, outPath, in.StartSec, in.EndSec); err != nil {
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
			Format:      format,
			StartSec:    in.StartSec,
			EndSec:      in.EndSec,
			DurationSec: dur,
			SizeBytes:   stat.Size(),
		}

		if !in.IncludeInline {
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
		if format == "wav" {
			mime = "audio/wav"
		}
		res := &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: fmt.Sprintf("Saved clip to %s (%.1fs, %d bytes)", outPath, dur, stat.Size())},
				&mcp.AudioContent{Data: data, MIMEType: mime},
			},
		}
		return res, out, nil
	})

	return mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
		return server
	}, nil)
}
