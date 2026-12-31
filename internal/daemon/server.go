package daemon

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/wjkoh/ghostaudio/internal/api"
	"github.com/wjkoh/ghostaudio/internal/config"
	"github.com/wjkoh/ghostaudio/internal/library"
	"github.com/wjkoh/ghostaudio/internal/mcpserver"
	"github.com/wjkoh/ghostaudio/internal/player"
	"github.com/wjkoh/ghostaudio/internal/player/darwin"
	"github.com/wjkoh/ghostaudio/internal/player/sonos"
)

// Server coordinates the catalog, local CoreAudio and Sonos zones, loopback
// control + read-only Streamable HTTP MCP, and optional HMAC-tokenized LAN
// media streaming.
type Server struct {
	cfg        config.Config
	version    string
	startedAt  time.Time
	streamKey  []byte
	catalog    *library.Catalog
	mcpHandler http.Handler

	mu          sync.RWMutex
	streams     map[string]string // deterministic HMAC token -> validated absolute audio file path
	zones       map[string]player.ZonePlayer
	localPlayer *darwin.Player
}

// New creates a daemon Server using a persistent chmod 600 stream.key inside
// cfg.StateDir when available so paused Sonos streams survive restarts.
func New(cfg config.Config, version string) (*Server, error) {
	key, err := loadOrCreateStreamKey(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	localPl, err := darwin.NewPlayer("mac-local", "Mac Local Speaker")
	if err != nil {
		return nil, err
	}
	srv := &Server{
		cfg:         cfg,
		version:     version,
		startedAt:   time.Now().UTC(),
		streamKey:   key,
		catalog:     library.NewCatalog(cfg),
		streams:     make(map[string]string),
		zones:       map[string]player.ZonePlayer{"mac-local": localPl},
		localPlayer: localPl,
	}
	srv.mcpHandler = mcpserver.NewHandler(version, srv)
	return srv, nil
}

// Close stops local CoreAudio playback and frees native resources.
func (s *Server) Close() {
	s.mu.Lock()
	lp := s.localPlayer
	s.localPlayer = nil
	s.mu.Unlock()
	if lp != nil {
		lp.Close()
	}
}

// Catalog exposes the scanned local consumed-media catalog.
func (s *Server) Catalog() *library.Catalog { return s.catalog }

// RegisterZone registers a ZonePlayer (such as a Sonos room or test double)
// under its normalized zone ID.
func (s *Server) RegisterZone(p player.ZonePlayer) {
	if p == nil {
		return
	}
	s.mu.Lock()
	s.zones[normalizeZoneID(p.ID())] = p
	s.mu.Unlock()
}

// ClipsDir returns the private scratch directory for extracted MCP audio clips.
func (s *Server) ClipsDir() string {
	return filepath.Join(s.cfg.StateDir, "clips")
}

// DiscoverSonos queries LAN Sonos S2 rooms via SSDP and ZoneGroupTopology and
// registers each discovered speaker as a controllable zone.
func (s *Server) DiscoverSonos(ctx context.Context) (int, error) {
	if !s.cfg.SonosEnabled {
		return 0, nil
	}
	client := sonos.NewClient()
	members, err := client.Discover(ctx, 2*time.Second)
	if err != nil || len(members) == 0 {
		return 0, err
	}

	coordBaseByUUID := make(map[string]string)
	baseByUUID := make(map[string]string)
	for _, m := range members {
		if u, err := url.Parse(m.Location); err == nil && u.Host != "" {
			base := u.Scheme + "://" + u.Host
			baseByUUID[m.UUID] = base
			if m.IsCoordinator {
				coordBaseByUUID[m.UUID] = base
			}
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	added := 0
	for _, m := range members {
		base := baseByUUID[m.UUID]
		if base == "" {
			continue
		}
		coordBase := coordBaseByUUID[m.CoordinatorID]
		if coordBase == "" {
			coordBase = base
		}
		zoneID := normalizeZoneID(m.ZoneName)
		s.zones[zoneID] = sonos.NewPlayer(client, zoneID, m.ZoneName, m.UUID, m.CoordinatorID, base, coordBase)
		added++
	}
	return added, nil
}

func normalizeZoneID(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	s = strings.ReplaceAll(s, " ", "-")
	if s == "" {
		return "sonos"
	}
	return s
}

// ZoneStatuses snapshots live status across all registered zones.
func (s *Server) ZoneStatuses(ctx context.Context) []api.ZoneStatus {
	s.mu.RLock()
	players := make([]player.ZonePlayer, 0, len(s.zones))
	for _, p := range s.zones {
		players = append(players, p)
	}
	s.mu.RUnlock()

	out := make([]api.ZoneStatus, 0, len(players))
	for _, p := range players {
		st, err := p.Status(ctx)
		if err != nil {
			out = append(out, api.ZoneStatus{
				ZoneID: p.ID(),
				Name:   p.Name(),
				Kind:   p.Kind(),
				State:  "UNREACHABLE",
			})
			continue
		}
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ZoneID < out[j].ZoneID })
	return out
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

// RegisterClipStream registers an extracted clip for tokenized HTTP serving
// when Sonos LAN streaming is enabled.
func (s *Server) RegisterClipStream(clipID, clipPath string) (string, error) {
	if !s.cfg.SonosEnabled {
		return "", nil
	}
	token, err := s.RegisterStream("clip:"+clipID, clipPath)
	if err != nil {
		return "", err
	}
	_, port, err := net.SplitHostPort(s.cfg.MediaAddr)
	if err != nil || port == "" {
		port = fmt.Sprintf("%d", config.DefaultMediaPort)
	}
	return fmt.Sprintf("http://127.0.0.1:%s/stream/%s/%s", port, token, url.PathEscape(filepath.Base(clipPath))), nil
}

func (s *Server) getZone(zoneID string) (player.ZonePlayer, error) {
	id := normalizeZoneID(zoneID)
	if zoneID == "" {
		id = "mac-local"
	}
	s.mu.RLock()
	p, ok := s.zones[id]
	s.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("unknown zone %q", id)
	}
	return p, nil
}

// ControlHandler serves loopback-only /healthz, /mcp, and /api/v1/* endpoints
// wrapped in Host and Origin validation to prevent DNS rebinding and CSRF.
func (s *Server) ControlHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/mcp", s.mcpHandler)

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		s.mu.RLock()
		zCount := len(s.zones)
		s.mu.RUnlock()
		writeJSON(w, http.StatusOK, api.HealthResponse{
			Status:    "ok",
			Version:   s.version,
			StartedAt: s.startedAt,
			Zones:     zCount,
		})
	})

	mux.HandleFunc("GET /api/v1/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"zones": s.ZoneStatuses(r.Context()),
		})
	})

	mux.HandleFunc("GET /api/v1/zones", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"zones":          s.ZoneStatuses(r.Context()),
			"darwin_devices": darwin.ListOutputDevices(),
		})
	})

	mux.HandleFunc("GET /api/v1/library", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		st := r.URL.Query().Get("source_type")
		items := s.catalog.Search(q, st, false, 100)
		writeJSON(w, http.StatusOK, map[string]any{
			"count": len(items),
			"items": items,
		})
	})

	mux.HandleFunc("POST /api/v1/scan", func(w http.ResponseWriter, r *http.Request) {
		n, err := s.catalog.Scan()
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"indexed": n})
	})

	mux.HandleFunc("POST /api/v1/play", s.handlePlay)
	mux.HandleFunc("POST /api/v1/pause", s.handleSimpleZoneAction(func(ctx context.Context, p player.ZonePlayer) error { return p.Pause(ctx) }))
	mux.HandleFunc("POST /api/v1/resume", s.handleSimpleZoneAction(func(ctx context.Context, p player.ZonePlayer) error { return p.Resume(ctx) }))
	mux.HandleFunc("POST /api/v1/stop", s.handleSimpleZoneAction(func(ctx context.Context, p player.ZonePlayer) error { return p.Stop(ctx) }))
	mux.HandleFunc("POST /api/v1/seek", s.handleSeek)
	mux.HandleFunc("POST /api/v1/volume", s.handleVolume)
	mux.HandleFunc("POST /api/v1/rate", s.handleRate)
	mux.HandleFunc("POST /api/v1/sleep", s.handleSleep)

	return loopbackGuard(mux)
}

func (s *Server) handlePlay(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ZoneID   string  `json:"zone_id"`
		MediaID  string  `json:"media_id"`
		Path     string  `json:"path"`
		StartSec float64 `json:"start_sec"`
		Force    bool    `json:"force"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	p, err := s.getZone(req.ZoneID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	if !req.Force && s.cfg.InQuietHours(p.ID(), time.Now().Hour()) {
		writeErr(w, http.StatusForbidden, fmt.Errorf("zone %q is in quiet hours (pass force=true to override)", p.ID()))
		return
	}

	targetPath := req.Path
	title := filepath.Base(targetPath)
	mediaID := req.MediaID
	if mediaID != "" {
		item, ok := s.catalog.Get(mediaID)
		if !ok {
			writeErr(w, http.StatusNotFound, fmt.Errorf("media_id %q not found", mediaID))
			return
		}
		targetPath = item.Path
		title = item.Title
	}
	if targetPath == "" {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("provide media_id or path"))
		return
	}
	if s.cfg.IsExcludedPath(targetPath) {
		writeErr(w, http.StatusForbidden, fmt.Errorf("path is inside excluded_roots"))
		return
	}

	playURI := targetPath
	if sp, ok := p.(*sonos.Player); ok {
		if !s.cfg.SonosEnabled {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("sonos LAN media streaming is disabled"))
			return
		}
		token, err := s.RegisterStream(mediaID, targetPath)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		lanIP, err := sonos.LocalIPForSpeaker(sp.SpeakerHost())
		if err != nil {
			writeErr(w, http.StatusBadGateway, err)
			return
		}
		_, port, _ := net.SplitHostPort(s.cfg.MediaAddr)
		if port == "" {
			port = fmt.Sprintf("%d", config.DefaultMediaPort)
		}
		playURI = fmt.Sprintf("http://%s:%s/stream/%s/%s", lanIP, port, token, url.PathEscape(filepath.Base(targetPath)))
	}

	if err := p.Play(r.Context(), playURI, title, req.StartSec); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "playing", "zone_id": p.ID(), "title": title})
}

func (s *Server) handleSimpleZoneAction(fn func(context.Context, player.ZonePlayer) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ZoneID string `json:"zone_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		p, err := s.getZone(req.ZoneID)
		if err != nil {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		if err := fn(r.Context(), p); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "zone_id": p.ID()})
	}
}

func (s *Server) handleSeek(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ZoneID string  `json:"zone_id"`
		Sec    float64 `json:"sec"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	p, err := s.getZone(req.ZoneID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	if err := p.Seek(r.Context(), req.Sec); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "zone_id": p.ID(), "sec": req.Sec})
}

func (s *Server) handleVolume(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ZoneID string `json:"zone_id"`
		Volume int    `json:"volume"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	p, err := s.getZone(req.ZoneID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	if err := s.cfg.ValidateVolume(p.ID(), req.Volume); err != nil {
		writeErr(w, http.StatusForbidden, err)
		return
	}
	if err := p.SetVolume(r.Context(), req.Volume); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "zone_id": p.ID(), "volume": req.Volume})
}

func (s *Server) handleRate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ZoneID string  `json:"zone_id"`
		Rate   float64 `json:"rate"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	p, err := s.getZone(req.ZoneID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	if err := p.SetRate(r.Context(), req.Rate); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "zone_id": p.ID(), "rate": req.Rate})
}

func (s *Server) handleSleep(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ZoneID  string `json:"zone_id"`
		Minutes int    `json:"minutes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	p, err := s.getZone(req.ZoneID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	if err := p.SetSleepTimer(r.Context(), time.Duration(req.Minutes)*time.Minute); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "zone_id": p.ID(), "minutes": req.Minutes})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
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
