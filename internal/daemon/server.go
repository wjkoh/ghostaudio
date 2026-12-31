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
	"github.com/wjkoh/ghostaudio/internal/podcasts/opml"
	"github.com/wjkoh/ghostaudio/internal/podcasts/rss"
	"github.com/wjkoh/ghostaudio/internal/store"
	"github.com/wjkoh/ghostaudio/internal/transcribe"
	"github.com/wjkoh/ghostaudio/internal/youtube"
)

// Server coordinates the catalog, SQLite FTS5 store, local CoreAudio and Sonos
// zones, loopback control + read-only Streamable HTTP MCP, and optional
// HMAC-tokenized LAN media streaming.
type Server struct {
	cfg            config.Config
	version        string
	startedAt      time.Time
	streamKey      []byte
	catalog        *library.Catalog
	store          *store.Store
	mcpHandler     http.Handler
	newTranscriber func(apiKey string) transcribe.Transcriber

	mu          sync.RWMutex
	streams     map[string]string // deterministic HMAC token -> validated absolute audio file path
	zones       map[string]player.ZonePlayer
	activeMedia map[string]activeZoneMedia // zone_id -> active catalog media metadata
	localPlayer *darwin.Player
}

type activeZoneMedia struct {
	MediaID string
	Title   string
	Artist  string
}

// New creates a daemon Server initialized with a persistent SQLite WAL database
// and chmod 600 stream.key inside cfg.StateDir.
func New(cfg config.Config, version string) (*Server, error) {
	key, err := loadOrCreateStreamKey(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	var st *store.Store
	if cfg.StateDir != "" {
		st, err = store.Open(filepath.Join(cfg.StateDir, "state.sqlite"))
		if err != nil {
			return nil, err
		}
	}
	localPl, err := darwin.NewPlayer("mac-local", "Mac Local Speaker")
	if err != nil {
		if st != nil {
			_ = st.Close()
		}
		return nil, err
	}
	srv := &Server{
		cfg:       cfg,
		version:   version,
		startedAt: time.Now().UTC(),
		streamKey: key,
		catalog:   library.NewCatalog(cfg),
		store:     st,
		newTranscriber: func(apiKey string) transcribe.Transcriber {
			return transcribe.NewGeminiClient(apiKey)
		},
		streams:     make(map[string]string),
		zones:       map[string]player.ZonePlayer{"mac-local": localPl},
		activeMedia: make(map[string]activeZoneMedia),
		localPlayer: localPl,
	}
	srv.mcpHandler = mcpserver.NewHandler(version, srv)
	return srv, nil
}

// Close stops local CoreAudio playback and closes SQLite cleanly.
func (s *Server) Close() {
	s.mu.Lock()
	lp := s.localPlayer
	s.localPlayer = nil
	s.mu.Unlock()
	if lp != nil {
		lp.Close()
	}
	if s.store != nil {
		_ = s.store.Close()
	}
}

// Catalog exposes the scanned local consumed-media catalog.
func (s *Server) Catalog() *library.Catalog { return s.catalog }

// Store exposes the persistent SQLite WAL + bilingual FTS5 store.
func (s *Server) Store() *store.Store { return s.store }

// RegisterZone registers a ZonePlayer under its normalized zone ID.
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

// ScanAndPersist scans configured media roots and syncs metadata into SQLite.
func (s *Server) ScanAndPersist() (int, error) {
	n, err := s.catalog.Scan()
	if err != nil {
		return 0, err
	}
	if s.store != nil {
		for _, item := range s.catalog.List() {
			_ = s.store.UpsertMedia(item)
		}
		if statuses, err := s.store.TranscriptStatuses(); err == nil {
			for id, st := range statuses {
				s.catalog.SetTranscriptStatus(id, st)
			}
		}
	}
	return n, nil
}

// DiscoverSonos queries LAN Sonos S2 rooms via SSDP multicast and falls back to
// configured static SonosHosts (via TCP port 1400 GetZoneGroupState) if SSDP
// returns no rooms.
func (s *Server) DiscoverSonos(ctx context.Context) (int, error) {
	if !s.cfg.SonosEnabled {
		return 0, nil
	}
	client := sonos.NewClient()
	members, err := client.Discover(ctx, 2*time.Second)
	if len(members) == 0 && len(s.cfg.SonosHosts) > 0 {
		for _, host := range s.cfg.SonosHosts {
			h := strings.TrimSpace(host)
			if h == "" {
				continue
			}
			base := h
			if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
				if !strings.Contains(base, ":") {
					base = "http://" + base + ":1400"
				} else {
					base = "http://" + base
				}
			}
			if found, seedErr := client.GetZoneGroupState(ctx, base); seedErr == nil && len(found) > 0 {
				members = found
				err = nil
				break
			} else if seedErr != nil {
				err = seedErr
			}
		}
	}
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
	activeCopy := make(map[string]activeZoneMedia, len(s.activeMedia))
	for k, v := range s.activeMedia {
		activeCopy[k] = v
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
		if st.MediaID == "" && st.Kind != "sonos" && st.State != "STOPPED" {
			if am, ok := activeCopy[st.ZoneID]; ok {
				st.MediaID = am.MediaID
				if st.Title == "" {
					st.Title = am.Title
				}
				if st.Artist == "" {
					st.Artist = am.Artist
				}
			}
		}
		if st.MediaID != "" {
			if item, ok := s.catalog.Get(st.MediaID); ok {
				if st.Title == "" {
					st.Title = item.Title
				}
				if st.Artist == "" {
					st.Artist = item.Artist
				}
				if ch := chapterAtPosition(item.Chapters, st.PositionSec); ch != "" {
					st.Chapter = ch
				}
			}
		}
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ZoneID < out[j].ZoneID })
	return out
}

func chapterAtPosition(chapters []api.Chapter, posSec float64) string {
	for _, ch := range chapters {
		if posSec >= ch.StartSec && (ch.EndSec <= ch.StartSec || posSec < ch.EndSec) {
			return ch.Title
		}
	}
	if len(chapters) > 0 && posSec >= chapters[len(chapters)-1].StartSec {
		return chapters[len(chapters)-1].Title
	}
	return ""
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
// local audio file over the LAN media server to Sonos speakers.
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
		writeJSON(w, http.StatusOK, map[string]any{"zones": s.ZoneStatuses(r.Context())})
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
		writeJSON(w, http.StatusOK, map[string]any{"count": len(items), "items": items})
	})

	mux.HandleFunc("POST /api/v1/scan", func(w http.ResponseWriter, r *http.Request) {
		n, err := s.ScanAndPersist()
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"indexed": n})
	})

	mux.HandleFunc("POST /api/v1/play", s.handlePlay)
	mux.HandleFunc("POST /api/v1/pause", s.handleSimpleZoneAction(func(ctx context.Context, p player.ZonePlayer) error {
		s.saveActiveZoneBookmark(ctx, p)
		return p.Pause(ctx)
	}))
	mux.HandleFunc("POST /api/v1/resume", s.handleSimpleZoneAction(func(ctx context.Context, p player.ZonePlayer) error { return p.Resume(ctx) }))
	mux.HandleFunc("POST /api/v1/stop", s.handleSimpleZoneAction(func(ctx context.Context, p player.ZonePlayer) error {
		s.saveActiveZoneBookmark(ctx, p)
		s.mu.Lock()
		delete(s.activeMedia, p.ID())
		s.mu.Unlock()
		return p.Stop(ctx)
	}))
	mux.HandleFunc("POST /api/v1/seek", s.handleSeek)
	mux.HandleFunc("POST /api/v1/volume", s.handleVolume)
	mux.HandleFunc("POST /api/v1/rate", s.handleRate)
	mux.HandleFunc("POST /api/v1/sleep", s.handleSleep)

	mux.HandleFunc("POST /api/v1/subscribe", s.handleSubscribe)
	mux.HandleFunc("POST /api/v1/import-opml", s.handleImportOPML)
	mux.HandleFunc("POST /api/v1/discover-sonos", s.handleDiscoverSonos)
	mux.HandleFunc("POST /api/v1/fetch-yt", s.handleFetchYT)
	mux.HandleFunc("POST /api/v1/fetch-episode", s.handleFetchEpisode)
	mux.HandleFunc("POST /api/v1/transcribe", s.handleTranscribe)

	return loopbackGuard(mux)
}

func (s *Server) handleSubscribe(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeErr(w, http.StatusInternalServerError, fmt.Errorf("store not initialized"))
		return
	}
	var req struct {
		FeedURL string `json:"feed_url"`
		Title   string `json:"title"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.FeedURL) == "" {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("provide feed_url"))
		return
	}
	title := strings.TrimSpace(req.Title)
	var author, feedErrStr string
	episodesImported := 0
	if ch, err := rss.FetchFeed(r.Context(), nil, req.FeedURL, 20); err == nil {
		if title == "" {
			title = ch.Title
		}
		author = ch.Author
		for _, ep := range ch.Episodes {
			if err := s.store.UpsertEpisode(store.Episode{
				GUID:          ep.GUID,
				FeedURL:       req.FeedURL,
				ShowTitle:     title,
				Title:         ep.Title,
				EnclosureURL:  ep.EnclosureURL,
				TranscriptURL: ep.TranscriptURL,
				DurationSec:   ep.DurationSec,
				Source:        "rss",
			}); err == nil {
				episodesImported++
			}
		}
	} else {
		feedErrStr = err.Error()
	}
	if title == "" {
		title = req.FeedURL
	}
	sub := store.Subscription{FeedURL: req.FeedURL, Title: title, Author: author, Source: "local"}
	if err := s.store.UpsertSubscription(sub); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	resp := map[string]any{
		"feed_url":          sub.FeedURL,
		"title":             sub.Title,
		"author":            sub.Author,
		"source":            sub.Source,
		"episodes_imported": episodesImported,
	}
	if feedErrStr != "" {
		resp["feed_error"] = feedErrStr
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleImportOPML(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeErr(w, http.StatusInternalServerError, fmt.Errorf("store not initialized"))
		return
	}
	var req struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Path) == "" {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("provide path"))
		return
	}
	feeds, err := opml.ParseFile(req.Path)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	for _, f := range feeds {
		_ = s.store.UpsertSubscription(store.Subscription{
			FeedURL: f.FeedURL,
			Title:   f.Title,
			Source:  "opml",
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"imported": len(feeds)})
}

func (s *Server) handleDiscoverSonos(w http.ResponseWriter, r *http.Request) {
	n, err := s.DiscoverSonos(r.Context())
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"discovered": n})
}

func (s *Server) handleFetchYT(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL     string `json:"url"`
		DestDir string `json:"dest_dir"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.URL) == "" {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("provide url"))
		return
	}
	dest := req.DestDir
	if dest == "" && len(s.cfg.LibraryRoots) > 0 {
		dest = filepath.Join(s.cfg.LibraryRoots[0], "youtube")
	}
	if s.cfg.IsExcludedPath(dest) {
		writeErr(w, http.StatusForbidden, fmt.Errorf("dest_dir is inside excluded_roots"))
		return
	}
	res, err := youtube.Fetch(r.Context(), s.cfg, req.URL, dest)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	_, _ = s.ScanAndPersist()
	if s.store != nil && len(res.Segments) > 0 {
		for _, it := range s.catalog.List() {
			if it.Path == res.AudioPath {
				_ = s.store.ReplaceTranscriptSegments(it.ID, "youtube", res.Segments)
				s.catalog.SetTranscriptStatus(it.ID, "youtube")
				break
			}
		}
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleFetchEpisode(w http.ResponseWriter, r *http.Request) {
	var req struct {
		EnclosureURL  string `json:"enclosure_url"`
		ShowTitle     string `json:"show_title"`
		Title         string `json:"title"`
		GUID          string `json:"guid"`
		TranscriptURL string `json:"transcript_url"`
		DestDir       string `json:"dest_dir"`
		Transcribe    bool   `json:"transcribe"`
		LanguageHint  string `json:"language_hint"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.EnclosureURL) == "" {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("provide enclosure_url"))
		return
	}
	dest := req.DestDir
	if dest == "" && len(s.cfg.LibraryRoots) > 0 {
		dest = filepath.Join(s.cfg.LibraryRoots[0], "podcasts")
	}
	if dest == "" {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("provide dest_dir or configure library_roots"))
		return
	}
	if s.cfg.IsExcludedPath(dest) {
		writeErr(w, http.StatusForbidden, fmt.Errorf("dest_dir is inside excluded_roots"))
		return
	}

	res, err := rss.FetchEpisode(r.Context(), nil, req.EnclosureURL, req.ShowTitle, req.Title, req.TranscriptURL, dest)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	_, _ = s.ScanAndPersist()

	var mediaID string
	for _, it := range s.catalog.List() {
		if it.Path == res.AudioPath {
			mediaID = it.ID
			break
		}
	}

	transcriptSource := res.TranscriptSource
	segCount := len(res.Segments)
	var transcriptErr string
	if s.store != nil && mediaID != "" {
		if len(res.Segments) > 0 {
			_ = s.store.ReplaceTranscriptSegments(mediaID, "rss", res.Segments)
			s.catalog.SetTranscriptStatus(mediaID, "rss")
		} else if req.Transcribe {
			if !s.cfg.AllowsAutoTranscribe("podcast") {
				transcriptErr = "podcast auto-transcription disabled by config"
			} else if apiKey, _, keyErr := s.cfg.ResolveGeminiAPIKey(); keyErr != nil {
				transcriptErr = keyErr.Error()
			} else {
				item, ok := s.catalog.Get(mediaID)
				day := time.Now().UTC().Format("2006-01-02")
				used, _ := s.store.DailyTranscribedMinutes(day)
				durMins := item.DurationSec / 60.0
				if !ok {
					transcriptErr = "downloaded file not found in catalog"
				} else if s.cfg.MaxTranscribeMinsPerDay > 0 && used+durMins > float64(s.cfg.MaxTranscribeMinsPerDay) {
					transcriptErr = fmt.Sprintf("daily transcription cap (%d min) would be exceeded", s.cfg.MaxTranscribeMinsPerDay)
				} else {
					client := s.newTranscriber(apiKey)
					if segs, tErr := client.TranscribeFile(r.Context(), item.Path, transcribe.Options{LanguageHint: req.LanguageHint}); tErr != nil {
						transcriptErr = tErr.Error()
					} else if len(segs) > 0 {
						_ = s.store.ReplaceTranscriptSegments(mediaID, "gemini", segs)
						s.catalog.SetTranscriptStatus(mediaID, "gemini")
						_ = s.store.RecordTranscribedMinutes(day, durMins)
						transcriptSource = "gemini"
						segCount = len(segs)
					}
				}
			}
		}
		if req.GUID != "" {
			_ = s.store.UpsertEpisode(store.Episode{
				GUID:          req.GUID,
				ShowTitle:     req.ShowTitle,
				Title:         req.Title,
				EnclosureURL:  req.EnclosureURL,
				TranscriptURL: req.TranscriptURL,
				MediaID:       mediaID,
				Source:        "rss",
			})
		}
	}

	resp := map[string]any{
		"media_id":          mediaID,
		"audio_path":        res.AudioPath,
		"size_bytes":        res.SizeBytes,
		"transcript_source": transcriptSource,
		"segments":          segCount,
	}
	if transcriptErr != "" {
		resp["transcript_error"] = transcriptErr
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleTranscribe(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeErr(w, http.StatusInternalServerError, fmt.Errorf("store not initialized"))
		return
	}
	var req struct {
		MediaID      string `json:"media_id"`
		LanguageHint string `json:"language_hint"`
		Force        bool   `json:"force"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.MediaID == "" {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("provide media_id"))
		return
	}
	item, ok := s.catalog.Get(req.MediaID)
	if !ok {
		writeErr(w, http.StatusNotFound, fmt.Errorf("media_id %q not found", req.MediaID))
		return
	}
	if !req.Force && !s.cfg.AllowsAutoTranscribe(item.SourceType) {
		writeErr(w, http.StatusForbidden, fmt.Errorf("source_type %q requires explicit force=true consent for cloud transcription", item.SourceType))
		return
	}

	day := time.Now().UTC().Format("2006-01-02")
	used, _ := s.store.DailyTranscribedMinutes(day)
	durMins := item.DurationSec / 60.0
	if s.cfg.MaxTranscribeMinsPerDay > 0 && used+durMins > float64(s.cfg.MaxTranscribeMinsPerDay) {
		writeErr(w, http.StatusTooManyRequests, fmt.Errorf("daily transcription cap (%d min) would be exceeded (used=%.1f, file=%.1f)", s.cfg.MaxTranscribeMinsPerDay, used, durMins))
		return
	}

	apiKey, _, err := s.cfg.ResolveGeminiAPIKey()
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	client := s.newTranscriber(apiKey)
	segs, err := client.TranscribeFile(r.Context(), item.Path, transcribe.Options{LanguageHint: req.LanguageHint})
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	if err := s.store.ReplaceTranscriptSegments(item.ID, "gemini", segs); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	s.catalog.SetTranscriptStatus(item.ID, "gemini")
	_ = s.store.RecordTranscribedMinutes(day, durMins)
	writeJSON(w, http.StatusOK, map[string]any{"media_id": item.ID, "segments": len(segs), "source": "gemini"})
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
	artist := ""
	mediaID := req.MediaID
	if mediaID != "" {
		item, ok := s.catalog.Get(mediaID)
		if !ok {
			writeErr(w, http.StatusNotFound, fmt.Errorf("media_id %q not found", mediaID))
			return
		}
		targetPath = item.Path
		title = item.Title
		artist = item.Artist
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
	var sonosPl *sonos.Player
	if sp, ok := p.(*sonos.Player); ok {
		sonosPl = sp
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

	if req.StartSec < 0 {
		req.StartSec = 0
	}
	if err := p.Play(r.Context(), playURI, title, req.StartSec); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if sonosPl != nil {
		sonosPl.SetActiveMedia(mediaID, title, artist, playURI)
	}
	s.mu.Lock()
	s.activeMedia[p.ID()] = activeZoneMedia{MediaID: mediaID, Title: title, Artist: artist}
	s.mu.Unlock()
	if s.store != nil && mediaID != "" {
		_ = s.store.SaveBookmark(mediaID, req.StartSec)
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "playing", "zone_id": p.ID(), "media_id": mediaID, "title": title})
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
	if req.Sec < 0 {
		req.Sec = 0
	}
	if err := p.Seek(r.Context(), req.Sec); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if s.store != nil {
		s.mu.RLock()
		am := s.activeMedia[p.ID()]
		s.mu.RUnlock()
		if am.MediaID != "" {
			_ = s.store.SaveBookmark(am.MediaID, req.Sec)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "zone_id": p.ID(), "sec": req.Sec})
}

func (s *Server) saveActiveZoneBookmark(ctx context.Context, p player.ZonePlayer) {
	if s.store == nil || p == nil {
		return
	}
	st, err := p.Status(ctx)
	if err != nil || st.PositionSec <= 0 {
		return
	}
	mediaID := st.MediaID
	if mediaID == "" {
		s.mu.RLock()
		mediaID = s.activeMedia[p.ID()].MediaID
		s.mu.RUnlock()
	}
	if mediaID != "" {
		_ = s.store.SaveBookmark(mediaID, st.PositionSec)
	}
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
	if req.Minutes < 0 {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("minutes must be >= 0"))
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
	u, err := url.Parse(origin)
	if err != nil || u.User != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	return isLoopbackHost(u.Host)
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
