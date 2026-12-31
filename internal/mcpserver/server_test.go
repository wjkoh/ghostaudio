package mcpserver

import (
	"context"
	"encoding/binary"
	"math"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/wjkoh/ghostaudio/internal/api"
	"github.com/wjkoh/ghostaudio/internal/config"
	"github.com/wjkoh/ghostaudio/internal/library"
	"github.com/wjkoh/ghostaudio/internal/store"
	"github.com/wjkoh/ghostaudio/internal/transcribe"
)

type fakeProvider struct {
	cat      *library.Catalog
	st       *store.Store
	clipsDir string
}

func (f *fakeProvider) Catalog() *library.Catalog { return f.cat }
func (f *fakeProvider) Store() *store.Store       { return f.st }
func (f *fakeProvider) ZoneStatuses(_ context.Context) []api.ZoneStatus {
	return []api.ZoneStatus{{ZoneID: "mac-local", Name: "Mac Local Speaker", Kind: "darwin", State: "STOPPED", Volume: 70, Rate: 1.0}}
}
func (f *fakeProvider) ClipsDir() string { return f.clipsDir }
func (f *fakeProvider) RegisterClipStream(clipID, _ string) (string, error) {
	return "http://127.0.0.1:7441/clips/" + clipID, nil
}

func writeTestWAV(t *testing.T, path string, sec float64) {
	t.Helper()
	const sr = 48000
	frames := int(sec * sr)
	dataBytes := frames * 4
	buf := make([]byte, 44+dataBytes)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(36+dataBytes))
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1)
	binary.LittleEndian.PutUint16(buf[22:24], 2)
	binary.LittleEndian.PutUint32(buf[24:28], sr)
	binary.LittleEndian.PutUint32(buf[28:32], sr*4)
	binary.LittleEndian.PutUint16(buf[32:34], 4)
	binary.LittleEndian.PutUint16(buf[34:36], 16)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(dataBytes))
	for i := 0; i < frames; i++ {
		v := uint16(int16(math.Sin(2*math.Pi*440*float64(i)/sr) * 12000))
		binary.LittleEndian.PutUint16(buf[44+i*4:], v)
		binary.LittleEndian.PutUint16(buf[44+i*4+2:], v)
	}
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestStreamableHTTPMCPFullReadOnlySurfaceAndTranscriptClip(t *testing.T) {
	tmp := t.TempDir()
	libDir := filepath.Join(tmp, "music")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestWAV(t, filepath.Join(libDir, "ambient_test.wav"), 4.0)

	cfg := config.Default()
	cfg.LibraryRoots = []string{libDir}
	cat := library.NewCatalog(cfg)
	if n, err := cat.Scan(); err != nil || n != 1 {
		t.Fatalf("Scan = %d, %v", n, err)
	}
	mediaID := cat.List()[0].ID

	st, err := store.Open(filepath.Join(tmp, "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if err := st.ReplaceTranscriptSegments(mediaID, "ttml", []transcribe.Segment{
		{StartSec: 1.0, EndSec: 2.2, Speaker: "Host", Text: "CoreAudio lock-free ring buffers prevent dropouts."},
	}); err != nil {
		t.Fatal(err)
	}

	prov := &fakeProvider{cat: cat, st: st, clipsDir: filepath.Join(tmp, "clips")}
	httpSrv := httptest.NewServer(NewHandler("0.1.0-test", prov))
	defer httpSrv.Close()

	ctx := context.Background()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: httpSrv.URL}, nil)
	if err != nil {
		t.Fatalf("MCP client connect failed: %v", err)
	}
	defer session.Close()

	toolsRes, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools failed: %v", err)
	}
	toolNames := make(map[string]bool)
	for _, tool := range toolsRes.Tools {
		toolNames[tool.Name] = true
	}
	for _, expected := range []string{
		"get_status", "list_zones", "search_library", "get_media_details",
		"get_recent_podcasts", "search_podcasts", "list_episodes",
		"search_transcripts", "get_transcript_context",
		"extract_clip", "extract_clip_by_transcript",
	} {
		if !toolNames[expected] {
			t.Fatalf("missing expected MCP tool %q in %v", expected, toolNames)
		}
	}
	for _, forbidden := range []string{"play", "pause", "set_volume", "subscribe"} {
		if toolNames[forbidden] {
			t.Fatalf("write tool %q must not be registered by default", forbidden)
		}
	}

	// Search transcripts -> extract clip by transcript with inline AudioContent.
	trClipRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "extract_clip_by_transcript",
		Arguments: map[string]any{
			"query":          "ring buffers",
			"pad_sec":        0.5,
			"format":         "m4a",
			"include_inline": true,
		},
	})
	if err != nil || trClipRes.IsError {
		t.Fatalf("extract_clip_by_transcript failed: res=%+v err=%v", trClipRes, err)
	}
	var gotAudio bool
	for _, c := range trClipRes.Content {
		if ac, ok := c.(*mcp.AudioContent); ok && ac.MIMEType == "audio/mp4" && len(ac.Data) > 0 {
			gotAudio = true
		}
	}
	if !gotAudio {
		t.Fatalf("expected inline AudioContent block with audio/mp4 bytes")
	}

	// Inline clip > 60s must be rejected cleanly.
	overRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "extract_clip",
		Arguments: map[string]any{
			"media_id":       mediaID,
			"start_sec":      0.0,
			"end_sec":        90.0,
			"include_inline": true,
		},
	})
	if err == nil && !overRes.IsError {
		t.Fatalf("expected inline clip > 60s to fail cap check")
	}
}
