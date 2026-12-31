package daemon

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/wjkoh/ghostaudio/internal/api"
	"github.com/wjkoh/ghostaudio/internal/config"
)

// Server hosts two isolated HTTP handlers: ControlHandler for loopback
// MCP/CLI/TUI traffic (protected against DNS rebinding and browser CSRF)
// and MediaHandler for HMAC-tokenized read-only Sonos LAN streaming.
type Server struct {
	cfg       config.Config
	version   string
	startedAt time.Time
	streamKey []byte

	mu      sync.RWMutex
	streams map[string]string // deterministic HMAC token -> validated absolute audio file path
}

// New creates a daemon Server using a persistent chmod 600 stream.key inside
// cfg.StateDir when available so paused Sonos streams survive restarts.
func New(cfg config.Config, version string) (*Server, error) {
	key, err := loadOrCreateStreamKey(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	return &Server{
		cfg:       cfg,
		version:   version,
		startedAt: time.Now().UTC(),
		streamKey: key,
		streams:   make(map[string]string),
	}, nil
}

func loadOrCreateStreamKey(stateDir string) ([]byte, error) {
	if stateDir == "" {
		raw := make([]byte, 32)
		if _, err := rand.Read(raw); err != nil {
			return nil, err
		}
		return raw, nil
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create state dir: %w", err)
	}
	keyPath := filepath.Join(stateDir, "stream.key")
	if data, err := os.ReadFile(keyPath); err == nil && len(data) == 32 {
		return data, nil
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	if err := os.WriteFile(keyPath, raw, 0o600); err != nil {
		return nil, fmt.Errorf("write stream key: %w", err)
	}
	return raw, nil
}

// StreamToken computes the deterministic HMAC-SHA256 token for a given mediaID
// and absolute file path.
func (s *Server) StreamToken(mediaID, absPath string) string {
	mac := hmac.New(sha256.New, s.streamKey)
	mac.Write([]byte(mediaID))
	mac.Write([]byte{0})
	mac.Write([]byte(absPath))
	return hex.EncodeToString(mac.Sum(nil))[:32]
}

// RegisterStream issues a deterministic read-only HMAC token for streaming a
// local audio file over the LAN media server to Sonos speakers. Paths inside
// user-configured excluded directories are rejected.
func (s *Server) RegisterStream(mediaID, path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if s.cfg.IsExcludedPath(abs) {
		return "", fmt.Errorf("refusing to register excluded path: %s", abs)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", fmt.Errorf("cannot register directory as audio stream: %s", abs)
	}
	token := s.StreamToken(mediaID, abs)
	s.mu.Lock()
	s.streams[token] = abs
	s.mu.Unlock()
	return token, nil
}

// ControlHandler serves loopback-only /healthz, /api/v1/*, and /mcp endpoints
// wrapped in Host and Origin validation to prevent DNS rebinding and CSRF.
func (s *Server) ControlHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(api.HealthResponse{
			Status:    "ok",
			Version:   s.version,
			StartedAt: s.startedAt,
			Zones:     0,
		})
	})
	mux.HandleFunc("GET /api/v1/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"zones": []api.ZoneStatus{},
		})
	})
	return loopbackGuard(mux)
}

func loopbackGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackHost(r.Host) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" && !isLoopbackOrigin(origin) {
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isLoopbackHost(hostport string) bool {
	if hostport == "" {
		return false
	}
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.Trim(strings.ToLower(host), "[]")
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func isLoopbackOrigin(origin string) bool {
	for _, prefix := range []string{"http://", "https://"} {
		if strings.HasPrefix(strings.ToLower(origin), prefix) {
			rest := origin[len(prefix):]
			if idx := strings.IndexByte(rest, '/'); idx >= 0 {
				rest = rest[:idx]
			}
			return isLoopbackHost(rest)
		}
	}
	return false
}

// MediaHandler serves strictly tokenized read-only HTTP byte-range audio streams
// for Sonos S2 speakers on LAN port 7441.
func (s *Server) MediaHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /stream/{token}/{filename}", s.handleStream)
	mux.HandleFunc("HEAD /stream/{token}/{filename}", s.handleStream)
	return mux
}

func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	s.mu.RLock()
	filePath, ok := s.streams[token]
	s.mu.RUnlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(filePath)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if mime := mimeForAudio(filePath); mime != "" {
		w.Header().Set("Content-Type", mime)
	}
	http.ServeContent(w, r, filepath.Base(filePath), info.ModTime(), f)
}

func mimeForAudio(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".flac":
		return "audio/flac"
	case ".m4a", ".m4b", ".mp4":
		return "audio/mp4"
	case ".mp3":
		return "audio/mpeg"
	case ".wav":
		return "audio/wav"
	default:
		return ""
	}
}
