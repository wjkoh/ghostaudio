package e2e_test

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/wjkoh/ghostaudio/internal/player/darwin"
)

func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func writeFixtureWAV(t *testing.T, path string, sec float64) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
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
		v := uint16(int16(math.Sin(2*math.Pi*440*float64(i)/sr) * 10000))
		binary.LittleEndian.PutUint16(buf[44+i*4:], v)
		binary.LittleEndian.PutUint16(buf[44+i*4+2:], v)
	}
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestBinarySubprocessCLIServeAndMCPE2E compiles the real ghostaudio binary,
// starts 'ghostaudio serve --sonos=false', drives CLI verbs against it, runs
// Streamable HTTP MCP clip extraction, and verifies graceful SIGTERM shutdown.
func TestBinarySubprocessCLIServeAndMCPE2E(t *testing.T) {
	tmp := t.TempDir()
	binPath := filepath.Join(tmp, "ghostaudio")

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	buildCmd := exec.Command("go", "build", "-tags", "sqlite_fts5", "-ldflags=-X main.version=0.2.0-e2e", "-o", binPath, "./cmd/ghostaudio")
	buildCmd.Dir = repoRoot
	buildCmd.Env = append(os.Environ(), "CGO_ENABLED=1")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build ghostaudio failed: %v\n%s", err, string(out))
	}

	// 1. CLI version and init checks.
	verOut, err := exec.Command(binPath, "version").CombinedOutput()
	if err != nil || !strings.Contains(string(verOut), "0.2.0-e2e") {
		t.Fatalf("ghostaudio version = %q, err=%v", string(verOut), err)
	}
	cfgPath := filepath.Join(tmp, "config.yaml")
	if out, err := exec.Command(binPath, "init", "--config", cfgPath).CombinedOutput(); err != nil {
		t.Fatalf("ghostaudio init failed: %v\n%s", err, string(out))
	}
	if _, err := os.Stat(cfgPath); err != nil {
		t.Fatalf("expected init config at %s: %v", cfgPath, err)
	}

	// 2. Prepare temp library with one synthetic WAV track.
	libDir := filepath.Join(tmp, "library")
	stateDir := filepath.Join(tmp, "state")
	writeFixtureWAV(t, filepath.Join(libDir, "music", "Demo Artist - Test Suite", "01_Track.wav"), 3.0)

	ctrlAddr := freeLoopbackAddr(t)
	serveCmd := exec.Command(binPath, "serve",
		"--config", cfgPath,
		"--sonos=false",
		"--control-addr", ctrlAddr,
		"--state-dir", stateDir,
		"--library-root", libDir,
	)
	var serveLogs strings.Builder
	serveCmd.Stdout = &serveLogs
	serveCmd.Stderr = &serveLogs
	if err := serveCmd.Start(); err != nil {
		t.Fatalf("start ghostaudio serve: %v", err)
	}
	defer func() {
		if serveCmd.Process != nil {
			_ = serveCmd.Process.Kill()
		}
	}()

	// Wait until /healthz responds 200 OK.
	ready := false
	for i := 0; i < 50; i++ {
		resp, err := http.Get("http://" + ctrlAddr + "/healthz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				ready = true
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !ready {
		t.Fatalf("daemon never became ready at %s\nlogs:\n%s", ctrlAddr, serveLogs.String())
	}

	runCLI := func(args ...string) (string, error) {
		cmd := exec.Command(binPath, args...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	// 3. Exercise real CLI verbs against the live subprocess daemon.
	if out, err := runCLI("status", "--control-addr", ctrlAddr); err != nil || !strings.Contains(out, "mac-local") {
		t.Fatalf("status failed: err=%v out=%s", err, out)
	}
	if out, err := runCLI("zones", "--control-addr", ctrlAddr); err != nil || !strings.Contains(out, "darwin_devices") {
		t.Fatalf("zones failed: err=%v out=%s", err, out)
	}
	if out, err := runCLI("scan", "--control-addr", ctrlAddr); err != nil || !strings.Contains(out, `"indexed":1`) {
		t.Fatalf("scan failed: err=%v out=%s", err, out)
	}
	if out, err := runCLI("vol", "--control-addr", ctrlAddr, "--zone", "mac-local", "45"); err != nil {
		t.Fatalf("vol 45 failed: err=%v out=%s", err, out)
	}
	if _, err := runCLI("vol", "--control-addr", ctrlAddr, "--zone", "mac-local", "99"); err == nil {
		t.Fatalf("expected vol 99 to fail mac-local 90 cap")
	}
	if out, err := runCLI("rate", "--control-addr", ctrlAddr, "--zone", "mac-local", "1.5"); err != nil {
		t.Fatalf("rate 1.5 failed: err=%v out=%s", err, out)
	}
	if out, err := runCLI("sleep", "--control-addr", ctrlAddr, "--zone", "mac-local", "10"); err != nil {
		t.Fatalf("sleep 10 failed: err=%v out=%s", err, out)
	}
	if out, err := runCLI("doctor"); err != nil || !strings.Contains(out, "library-root") {
		t.Fatalf("doctor failed: err=%v out=%s", err, out)
	}

	// 4. Connect real MCP client to the running ghostaudio subprocess at /mcp.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	client := mcp.NewClient(&mcp.Implementation{Name: "e2e-mcp-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: "http://" + ctrlAddr + "/mcp"}, nil)
	if err != nil {
		t.Fatalf("MCP connect to subprocess failed: %v\nlogs:\n%s", err, serveLogs.String())
	}
	defer session.Close()

	searchRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "search_library",
		Arguments: map[string]any{"query": "Test Suite"},
	})
	if err != nil || searchRes.IsError {
		t.Fatalf("MCP search_library failed: res=%+v err=%v", searchRes, err)
	}
	var searchOut struct {
		Count int `json:"count"`
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(searchRes.Content[0].(*mcp.TextContent).Text), &searchOut); err != nil {
		t.Fatalf("parse search_library output: %v", err)
	}
	if searchOut.Count != 1 || len(searchOut.Items) != 1 {
		t.Fatalf("expected 1 search result, got %+v", searchOut)
	}
	mediaID := searchOut.Items[0].ID

	detailsRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_media_details",
		Arguments: map[string]any{"media_id": mediaID},
	})
	if err != nil || detailsRes.IsError {
		t.Fatalf("MCP get_media_details failed: res=%+v err=%v", detailsRes, err)
	}

	clipRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "extract_clip",
		Arguments: map[string]any{
			"media_id":  mediaID,
			"start_sec": 0.5,
			"end_sec":   1.75,
			"format":    "m4a",
		},
	})
	if err != nil || clipRes.IsError {
		t.Fatalf("MCP extract_clip failed: res=%+v err=%v", clipRes, err)
	}
	var clipOut struct {
		ClipPath string `json:"clip_path"`
	}
	if err := json.Unmarshal([]byte(clipRes.Content[0].(*mcp.TextContent).Text), &clipOut); err != nil {
		t.Fatalf("parse extract_clip output: %v", err)
	}
	info, err := darwin.ProbeFile(clipOut.ClipPath)
	if err != nil {
		t.Fatalf("native ProbeFile on MCP-sliced clip %s failed: %v", clipOut.ClipPath, err)
	}
	if math.Abs(info.DurationSec-1.25) > 0.2 {
		t.Fatalf("MCP-sliced clip duration = %.3f, want ~1.25", info.DurationSec)
	}

	// 5. Graceful SIGTERM shutdown must exit 0.
	if err := serveCmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- serveCmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ghostaudio serve exited non-zero on SIGTERM: %v\nlogs:\n%s", err, serveLogs.String())
		}
	case <-time.After(6 * time.Second):
		t.Fatalf("ghostaudio serve did not exit within 6s after SIGTERM\nlogs:\n%s", serveLogs.String())
	}
	fmt.Printf("E2E verified cleanly: clip=%s duration=%.2fs\n", clipOut.ClipPath, info.DurationSec)
}
