package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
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

	mu                 sync.RWMutex
	historyMu          sync.Mutex
	streams            map[string]string // deterministic HMAC token -> validated absolute audio file path
	zones              map[string]player.ZonePlayer
	activeMedia        map[string]activeZoneMedia // zone_id -> active catalog media metadata
	interrupted        map[string]api.QueueItem   // zone_id -> last externally interrupted item for resume
	queues             map[string][]api.QueueItem // zone_id -> pending FIFO tracks
	repeatQueue        map[string]bool            // zone_id -> loop completed tracks back to tail of queue
	repeatCancel       map[string]context.CancelFunc
	repeatGen          uint64
	repeatPollInterval time.Duration
	repeatWG           sync.WaitGroup
	localPlayer        *darwin.Player
}

type activeZoneMedia struct {
	MediaID     string
	Title       string
	Artist      string
	DurationSec float64
	RepeatPass  int
	RepeatTotal int
	Gen         uint64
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
		streams:            make(map[string]string),
		zones:              map[string]player.ZonePlayer{"mac-local": localPl},
		activeMedia:        make(map[string]activeZoneMedia),
		interrupted:        make(map[string]api.QueueItem),
		queues:             make(map[string][]api.QueueItem),
		repeatQueue:        make(map[string]bool),
		repeatCancel:       make(map[string]context.CancelFunc),
		repeatPollInterval: 2 * time.Second,
		localPlayer:        localPl,
	}
	if st != nil {
		if persistedQueues, err := st.LoadAllZoneQueues(); err == nil {
			srv.queues = persistedQueues
		}
		if persistedRepeat, err := st.LoadAllZoneRepeatQueue(); err == nil {
			srv.repeatQueue = persistedRepeat
		}
	}
	srv.mcpHandler = mcpserver.NewHandler(version, srv)
	return srv, nil
}

// Close stops repeat watchers, local CoreAudio playback, and closes SQLite cleanly.
func (s *Server) Close() {
	s.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(s.repeatCancel))
	for id, fn := range s.repeatCancel {
		cancels = append(cancels, fn)
		delete(s.repeatCancel, id)
	}
	lp := s.localPlayer
	s.localPlayer = nil
	s.mu.Unlock()
	for _, fn := range cancels {
		fn()
	}
	s.repeatWG.Wait()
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

// CatalogReader implements mcpserver.Provider with a read-only catalog interface.
func (s *Server) CatalogReader() mcpserver.CatalogReader { return s.catalog }

// TranscriptStore implements mcpserver.Provider with a read-only store interface.
func (s *Server) TranscriptStore() mcpserver.TranscriptStore {
	if s.store == nil {
		return nil
	}
	return s.store
}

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
		// Automatically index any .json3/.vtt caption sidecars next to cataloged tracks.
		for _, item := range s.catalog.List() {
			if item.TranscriptStatus != "none" {
				continue
			}
			if segs := youtube.LoadSubtitleSidecars(item.Path); len(segs) > 0 {
				if err := s.store.ReplaceTranscriptSegments(item.ID, "youtube", segs); err == nil {
					s.catalog.SetTranscriptStatus(item.ID, "youtube")
				}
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
	queueLens := make(map[string]int, len(s.queues))
	for k, q := range s.queues {
		if len(q) > 0 {
			queueLens[k] = len(q)
		}
	}
	repeatQueues := make(map[string]bool, len(s.repeatQueue))
	for k, v := range s.repeatQueue {
		if v {
			repeatQueues[k] = true
		}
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
		if am, ok := activeCopy[st.ZoneID]; ok {
			if st.MediaID == "" && st.Kind != "sonos" && st.State != "STOPPED" {
				st.MediaID = am.MediaID
				if st.Title == "" {
					st.Title = am.Title
				}
				if st.Artist == "" {
					st.Artist = am.Artist
				}
			}
			if am.RepeatTotal != 0 && (st.MediaID == "" || st.MediaID == am.MediaID) {
				st.RepeatPass = am.RepeatPass
				st.RepeatTotal = am.RepeatTotal
			}
		}
		if qLen := queueLens[st.ZoneID]; qLen > 0 {
			st.QueueLen = qLen
		}
		if repeatQueues[st.ZoneID] {
			st.RepeatQueue = true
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
	mux.HandleFunc("POST /api/v1/resume", s.handleResume)
	mux.HandleFunc("POST /api/v1/stop", s.handleSimpleZoneAction(func(ctx context.Context, p player.ZonePlayer) error {
		s.saveActiveZoneBookmark(ctx, p)
		s.cancelRepeat(p.ID())
		s.mu.Lock()
		delete(s.activeMedia, p.ID())
		delete(s.interrupted, p.ID())
		s.mu.Unlock()
		return p.Stop(ctx)
	}))
	mux.HandleFunc("POST /api/v1/seek", s.handleSeek)
	mux.HandleFunc("POST /api/v1/volume", s.handleVolume)
	mux.HandleFunc("POST /api/v1/rate", s.handleRate)
	mux.HandleFunc("POST /api/v1/sleep", s.handleSleep)
	mux.HandleFunc("GET /api/v1/queue", s.handleQueueGet)
	mux.HandleFunc("POST /api/v1/queue/add", s.handleQueueAdd)
	mux.HandleFunc("POST /api/v1/queue/clear", s.handleQueueClear)
	mux.HandleFunc("POST /api/v1/queue/repeat", s.handleQueueRepeat)
	mux.HandleFunc("POST /api/v1/next", s.handleNext)
	mux.HandleFunc("POST /api/v1/group", s.handleGroup)
	mux.HandleFunc("POST /api/v1/ungroup", s.handleUngroup)
	mux.HandleFunc("GET /api/v1/history", s.handleHistory)

	mux.HandleFunc("POST /api/v1/subscribe", s.handleSubscribe)
	mux.HandleFunc("POST /api/v1/import-opml", s.handleImportOPML)
	mux.HandleFunc("POST /api/v1/discover-sonos", s.handleDiscoverSonos)
	mux.HandleFunc("POST /api/v1/fetch-yt", s.handleFetchYT)
	mux.HandleFunc("POST /api/v1/stage-yt", s.handleStageYT)
	mux.HandleFunc("POST /api/v1/fetch-episode", s.handleFetchEpisode)
	mux.HandleFunc("POST /api/v1/transcribe", s.handleTranscribe)

	return loopbackGuard(mux)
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
