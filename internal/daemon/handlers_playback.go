package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/wjkoh/ghostaudio/internal/api"
	"github.com/wjkoh/ghostaudio/internal/config"
	"github.com/wjkoh/ghostaudio/internal/player"
	"github.com/wjkoh/ghostaudio/internal/player/sonos"
)

func (s *Server) handlePlay(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ZoneID      string  `json:"zone_id"`
		MediaID     string  `json:"media_id"`
		Path        string  `json:"path"`
		Album       string  `json:"album"`
		StartSec    float64 `json:"start_sec"`
		Repeat      int     `json:"repeat"`
		RepeatQueue *bool   `json:"repeat_queue,omitempty"`
		Force       bool    `json:"force"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if req.Repeat < -1 {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("repeat must be >= 1, or -1 for continuous loop"))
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

	var first api.QueueItem
	var rest []api.QueueItem
	if strings.TrimSpace(req.Album) != "" {
		tracks := s.resolveAlbumTracks(req.Album)
		if len(tracks) == 0 {
			writeErr(w, http.StatusNotFound, fmt.Errorf("album %q not found in catalog", req.Album))
			return
		}
		for i, tr := range tracks {
			qi := api.QueueItem{
				MediaID: tr.ID,
				Path:    tr.Path,
				Title:   tr.Title,
				Artist:  tr.Artist,
				Repeat:  req.Repeat,
			}
			if i == 0 {
				qi.StartSec = req.StartSec
				first = qi
			} else {
				rest = append(rest, qi)
			}
		}
	} else {
		first = api.QueueItem{
			MediaID:  req.MediaID,
			Path:     req.Path,
			StartSec: req.StartSec,
			Repeat:   req.Repeat,
		}
	}

	if req.RepeatQueue != nil {
		s.mu.Lock()
		if *req.RepeatQueue {
			s.repeatQueue[p.ID()] = true
		} else {
			delete(s.repeatQueue, p.ID())
		}
		s.mu.Unlock()
		if s.store != nil {
			_ = s.store.SetZoneRepeatQueue(p.ID(), *req.RepeatQueue)
		}
	}

	if strings.TrimSpace(req.Album) != "" || len(rest) > 0 {
		s.mu.Lock()
		if len(rest) > 0 {
			s.queues[p.ID()] = rest
		} else {
			delete(s.queues, p.ID())
		}
		s.mu.Unlock()
		s.persistZoneQueue(p.ID(), rest)
	}

	resp, statusCode, err := s.startQueueItem(r.Context(), p, first)
	if err != nil {
		writeErr(w, statusCode, err)
		return
	}
	if len(rest) > 0 {
		resp["queued"] = len(rest)
	}
	s.mu.RLock()
	if s.repeatQueue[p.ID()] {
		resp["repeat_queue"] = true
	}
	s.mu.RUnlock()
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) resolveAlbumTracks(album string) []api.MediaItem {
	needle := strings.ToLower(strings.TrimSpace(album))
	if needle == "" {
		return nil
	}
	var exact, partial []api.MediaItem
	for _, it := range s.catalog.List() {
		a := strings.ToLower(strings.TrimSpace(it.Album))
		if a == "" {
			continue
		}
		if a == needle {
			exact = append(exact, it)
		} else if strings.Contains(a, needle) {
			partial = append(partial, it)
		}
	}
	matches := exact
	if len(matches) == 0 {
		matches = partial
	}
	sort.Slice(matches, func(i, j int) bool { return matches[i].Path < matches[j].Path })
	return matches
}

func (s *Server) startQueueItem(ctx context.Context, p player.ZonePlayer, item api.QueueItem) (map[string]any, int, error) {
	repeatTotal := item.Repeat
	if repeatTotal == 0 {
		repeatTotal = 1
	}
	targetPath := item.Path
	title := item.Title
	artist := item.Artist
	durationSec := 0.0
	mediaID := item.MediaID
	if mediaID != "" {
		catItem, ok := s.catalog.Get(mediaID)
		if !ok {
			return nil, http.StatusNotFound, fmt.Errorf("media_id %q not found", mediaID)
		}
		targetPath = catItem.Path
		title = catItem.Title
		artist = catItem.Artist
		durationSec = catItem.DurationSec
	}
	if targetPath == "" {
		return nil, http.StatusBadRequest, fmt.Errorf("provide media_id, path, or album")
	}
	if title == "" {
		title = filepath.Base(targetPath)
	}
	if s.cfg.IsExcludedPath(targetPath) {
		return nil, http.StatusForbidden, fmt.Errorf("path is inside excluded_roots")
	}

	playURI := targetPath
	lanPlayer, isLAN := p.(player.LANStreamer)
	if isLAN {
		if !s.cfg.SonosEnabled {
			return nil, http.StatusBadRequest, fmt.Errorf("sonos LAN media streaming is disabled")
		}
		token, err := s.RegisterStream(mediaID, targetPath)
		if err != nil {
			return nil, http.StatusBadRequest, err
		}
		lanIP, err := sonos.LocalIPForSpeaker(lanPlayer.SpeakerHost())
		if err != nil {
			return nil, http.StatusBadGateway, err
		}
		_, port, _ := net.SplitHostPort(s.cfg.MediaAddr)
		if port == "" {
			port = fmt.Sprintf("%d", config.DefaultMediaPort)
		}
		playURI = fmt.Sprintf("http://%s:%s/stream/%s/%s", lanIP, port, token, url.PathEscape(filepath.Base(targetPath)))
	}

	startSec := item.StartSec
	if startSec < 0 {
		startSec = 0
	}
	s.cancelRepeat(p.ID())
	if err := p.Play(ctx, playURI, title, startSec); err != nil {
		return nil, http.StatusInternalServerError, err
	}
	if isLAN {
		lanPlayer.SetActiveMedia(mediaID, title, artist, playURI)
	}

	var repeatPass, shownRepeatTotal int
	if repeatTotal > 1 || repeatTotal == -1 {
		repeatPass = 1
		shownRepeatTotal = repeatTotal
	}
	s.mu.Lock()
	s.repeatGen++
	gen := s.repeatGen
	delete(s.interrupted, p.ID())
	s.activeMedia[p.ID()] = activeZoneMedia{
		MediaID:     mediaID,
		Title:       title,
		Artist:      artist,
		DurationSec: durationSec,
		RepeatPass:  repeatPass,
		RepeatTotal: shownRepeatTotal,
		Gen:         gen,
	}
	s.mu.Unlock()
	s.startZoneWatcher(p, isLAN, lanPlayer, playURI, targetPath, mediaID, title, artist, startSec, durationSec, repeatTotal, gen)

	if s.store != nil && mediaID != "" {
		_ = s.store.SaveBookmark(mediaID, startSec)
	}
	resp := map[string]any{"status": "playing", "zone_id": p.ID(), "media_id": mediaID, "title": title}
	if shownRepeatTotal != 0 {
		resp["repeat_pass"] = repeatPass
		resp["repeat_total"] = shownRepeatTotal
	}
	return resp, http.StatusOK, nil
}

func (s *Server) cancelRepeat(zoneID string) {
	s.mu.Lock()
	cancel, ok := s.repeatCancel[zoneID]
	if ok {
		delete(s.repeatCancel, zoneID)
	}
	s.mu.Unlock()
	if ok && cancel != nil {
		cancel()
	}
}

func (s *Server) startZoneWatcher(
	p player.ZonePlayer,
	isLAN bool,
	lanPlayer player.LANStreamer,
	playURI, targetPath, mediaID, title, artist string,
	initialStartSec, durationSec float64,
	repeatTotal int,
	gen uint64,
) {
	ctx, cancel := context.WithCancel(context.Background())
	zoneID := p.ID()
	s.mu.Lock()
	if prev, ok := s.repeatCancel[zoneID]; ok && prev != nil {
		prev()
	}
	s.repeatCancel[zoneID] = cancel
	interval := s.repeatPollInterval
	if interval <= 0 {
		interval = 2 * time.Second
	}
	s.mu.Unlock()

	s.repeatWG.Add(1)
	go func() {
		defer s.repeatWG.Done()
		defer func() {
			s.mu.Lock()
			if am, ok := s.activeMedia[zoneID]; ok && am.Gen == gen {
				am.RepeatPass = 0
				am.RepeatTotal = 0
				s.activeMedia[zoneID] = am
				delete(s.repeatCancel, zoneID)
			}
			s.mu.Unlock()
		}()

		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		currentPass := 1
		sawPlaying := false
		lastPosSec := initialStartSec
		lastSavedPos := initialStartSec
		saveInterrupted := func(reason string, dur float64) {
			if s.store != nil && mediaID != "" && lastPosSec > 0 {
				_ = s.store.SaveBookmark(mediaID, lastPosSec)
			}
			remRepeat := 1
			if repeatTotal == -1 {
				remRepeat = -1
			} else if repeatTotal > currentPass {
				remRepeat = repeatTotal - currentPass + 1
			}
			s.mu.Lock()
			if am, ok := s.activeMedia[zoneID]; ok && am.Gen == gen {
				s.interrupted[zoneID] = api.QueueItem{
					MediaID:  mediaID,
					Path:     targetPath,
					Title:    title,
					Artist:   artist,
					StartSec: lastPosSec,
					Repeat:   remRepeat,
				}
			}
			s.mu.Unlock()
			s.appendHistoryEvent(api.HistoryEvent{
				CompletedAt: time.Now().UTC(),
				EventType:   "interrupted",
				Reason:      reason,
				ZoneID:      zoneID,
				MediaID:     mediaID,
				Title:       title,
				Artist:      artist,
				PositionSec: lastPosSec,
				Passes:      currentPass,
				RepeatTotal: repeatTotal,
				DurationSec: dur,
			})
		}

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}

			s.mu.RLock()
			am, stillActive := s.activeMedia[zoneID]
			s.mu.RUnlock()
			if !stillActive || am.Gen != gen {
				return
			}

			st, err := p.Status(ctx)
			if err != nil {
				continue
			}

			dur := durationSec
			if dur <= 0 {
				dur = st.DurationSec
			}

			// Abort immediately if external media (e.g., Sonos TV/AirPlay) took over,
			// preserving the last known playhead bookmark and remaining repeat passes.
			if isLAN && mediaID != "" && st.MediaID != mediaID && (st.State == "PLAYING" || st.State == "TRANSITIONING") {
				saveInterrupted("external_takeover", dur)
				return
			}

			switch st.State {
			case "PLAYING", "TRANSITIONING":
				sawPlaying = true
				if st.PositionSec > 0 && (mediaID == "" || st.MediaID == "" || st.MediaID == mediaID) {
					lastPosSec = st.PositionSec
					if s.store != nil && mediaID != "" && (lastPosSec-lastSavedPos >= 10 || lastSavedPos-lastPosSec >= 10) {
						_ = s.store.SaveBookmark(mediaID, lastPosSec)
						lastSavedPos = lastPosSec
					}
				}
				continue
			case "PAUSED", "PAUSED_PLAYBACK":
				if st.PositionSec > 0 && (mediaID == "" || st.MediaID == "" || st.MediaID == mediaID) {
					lastPosSec = st.PositionSec
				}
				continue
			case "STOPPED":
				if !sawPlaying {
					continue
				}
				// Distinguish a natural end-of-track (position reset to 0 or within 5s of end)
				// from an external mid-track stop or sleep timer.
				if st.PositionSec > 0 && st.DurationSec > 0 && st.PositionSec < st.DurationSec-5 {
					lastPosSec = st.PositionSec
					saveInterrupted("stopped_mid_track", dur)
					return
				}
				if repeatTotal == -1 || currentPass < repeatTotal {
					nextPass := currentPass + 1
					if err := p.Play(ctx, playURI, title, 0); err != nil {
						return
					}
					if isLAN && lanPlayer != nil {
						lanPlayer.SetActiveMedia(mediaID, title, artist, playURI)
					}
					currentPass = nextPass
					sawPlaying = false
					lastPosSec = 0
					lastSavedPos = 0
					s.mu.Lock()
					if cur, ok := s.activeMedia[zoneID]; ok && cur.Gen == gen {
						cur.RepeatPass = currentPass
						s.activeMedia[zoneID] = cur
					}
					s.mu.Unlock()
					continue
				}

				// Final pass finished cleanly: clear saved bookmark and log completion event.
				if s.store != nil && mediaID != "" {
					_ = s.store.SaveBookmark(mediaID, 0)
				}
				s.appendHistoryEvent(api.HistoryEvent{
					CompletedAt: time.Now().UTC(),
					EventType:   "completed",
					ZoneID:      zoneID,
					MediaID:     mediaID,
					Title:       title,
					Artist:      artist,
					Passes:      currentPass,
					RepeatTotal: repeatTotal,
					DurationSec: dur,
				})

				// Pop and start next queued item if any; when repeat_queue is enabled, recycle finished item to the tail first.
				finishedItem := api.QueueItem{
					MediaID: mediaID,
					Path:    targetPath,
					Title:   title,
					Artist:  artist,
					Repeat:  1,
				}
				nextItem, hasNext := s.popNextQueueItem(zoneID, gen, &finishedItem)
				if !hasNext {
					return
				}
				go func() {
					_, _, _ = s.startQueueItem(context.Background(), p, nextItem)
				}()
				return
			}
		}
	}()
}

func (s *Server) handleResume(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ZoneID string `json:"zone_id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	p, err := s.getZone(req.ZoneID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}

	s.mu.RLock()
	interruptedItem, hasInterrupted := s.interrupted[p.ID()]
	s.mu.RUnlock()

	if hasInterrupted {
		st, stErr := p.Status(r.Context())
		if stErr == nil && st.State != "PAUSED" && st.State != "PAUSED_PLAYBACK" {
			resp, statusCode, err := s.startQueueItem(r.Context(), p, interruptedItem)
			if err != nil {
				writeErr(w, statusCode, err)
				return
			}
			resp["resumed_from_sec"] = interruptedItem.StartSec
			writeJSON(w, http.StatusOK, resp)
			return
		}
	}

	if err := p.Resume(r.Context()); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "zone_id": p.ID()})
}

func (s *Server) persistZoneQueue(zoneID string, items []api.QueueItem) {
	if s.store == nil {
		return
	}
	_ = s.store.ReplaceZoneQueue(zoneID, items)
}

func (s *Server) popNextQueueItem(zoneID string, expectedGen uint64, finishedItem *api.QueueItem) (api.QueueItem, bool) {
	s.mu.Lock()
	if expectedGen != 0 {
		if am, ok := s.activeMedia[zoneID]; !ok || am.Gen != expectedGen {
			s.mu.Unlock()
			return api.QueueItem{}, false
		}
	}
	if finishedItem != nil && s.repeatQueue[zoneID] && (finishedItem.MediaID != "" || finishedItem.Path != "") {
		s.queues[zoneID] = append(s.queues[zoneID], *finishedItem)
	}
	q := s.queues[zoneID]
	if len(q) == 0 {
		s.mu.Unlock()
		return api.QueueItem{}, false
	}
	next := q[0]
	var remaining []api.QueueItem
	if len(q) == 1 {
		delete(s.queues, zoneID)
	} else {
		remaining = append([]api.QueueItem(nil), q[1:]...)
		s.queues[zoneID] = remaining
	}
	s.mu.Unlock()
	s.persistZoneQueue(zoneID, remaining)
	return next, true
}

func (s *Server) handleQueueGet(w http.ResponseWriter, r *http.Request) {
	zoneID := r.URL.Query().Get("zone_id")
	p, err := s.getZone(zoneID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	s.mu.RLock()
	items := append([]api.QueueItem(nil), s.queues[p.ID()]...)
	repQueue := s.repeatQueue[p.ID()]
	s.mu.RUnlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"zone_id":      p.ID(),
		"count":        len(items),
		"repeat_queue": repQueue,
		"items":        items,
	})
}

func (s *Server) handleQueueRepeat(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ZoneID  string `json:"zone_id"`
		Enabled bool   `json:"enabled"`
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
	s.mu.Lock()
	if req.Enabled {
		s.repeatQueue[p.ID()] = true
	} else {
		delete(s.repeatQueue, p.ID())
	}
	qLen := len(s.queues[p.ID()])
	s.mu.Unlock()
	if s.store != nil {
		_ = s.store.SetZoneRepeatQueue(p.ID(), req.Enabled)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":       "ok",
		"zone_id":      p.ID(),
		"repeat_queue": req.Enabled,
		"queue_len":    qLen,
	})
}

func (s *Server) handleQueueAdd(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ZoneID   string  `json:"zone_id"`
		MediaID  string  `json:"media_id"`
		Path     string  `json:"path"`
		Album    string  `json:"album"`
		StartSec float64 `json:"start_sec"`
		Repeat   int     `json:"repeat"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if req.Repeat < -1 {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("repeat must be >= 1, or -1 for continuous loop"))
		return
	}
	p, err := s.getZone(req.ZoneID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}

	var toAdd []api.QueueItem
	if strings.TrimSpace(req.Album) != "" {
		tracks := s.resolveAlbumTracks(req.Album)
		if len(tracks) == 0 {
			writeErr(w, http.StatusNotFound, fmt.Errorf("album %q not found in catalog", req.Album))
			return
		}
		for _, tr := range tracks {
			toAdd = append(toAdd, api.QueueItem{
				MediaID: tr.ID,
				Path:    tr.Path,
				Title:   tr.Title,
				Artist:  tr.Artist,
				Repeat:  req.Repeat,
			})
		}
	} else {
		item := api.QueueItem{
			MediaID:  req.MediaID,
			Path:     req.Path,
			StartSec: req.StartSec,
			Repeat:   req.Repeat,
		}
		if item.MediaID != "" {
			catItem, ok := s.catalog.Get(item.MediaID)
			if !ok {
				writeErr(w, http.StatusNotFound, fmt.Errorf("media_id %q not found", item.MediaID))
				return
			}
			item.Path = catItem.Path
			item.Title = catItem.Title
			item.Artist = catItem.Artist
		}
		if item.Path == "" {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("provide media_id, path, or album"))
			return
		}
		if item.Title == "" {
			item.Title = filepath.Base(item.Path)
		}
		if s.cfg.IsExcludedPath(item.Path) {
			writeErr(w, http.StatusForbidden, fmt.Errorf("path is inside excluded_roots"))
			return
		}
		toAdd = append(toAdd, item)
	}

	s.mu.Lock()
	s.queues[p.ID()] = append(s.queues[p.ID()], toAdd...)
	updated := append([]api.QueueItem(nil), s.queues[p.ID()]...)
	qLen := len(updated)
	s.mu.Unlock()
	s.persistZoneQueue(p.ID(), updated)
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "zone_id": p.ID(), "added": len(toAdd), "queue_len": qLen})
}

func (s *Server) handleQueueClear(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ZoneID string `json:"zone_id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	p, err := s.getZone(req.ZoneID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	s.mu.Lock()
	cleared := len(s.queues[p.ID()])
	delete(s.queues, p.ID())
	s.mu.Unlock()
	s.persistZoneQueue(p.ID(), nil)
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "zone_id": p.ID(), "cleared": cleared})
}

func (s *Server) handleNext(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ZoneID string `json:"zone_id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	p, err := s.getZone(req.ZoneID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	nextItem, ok := s.popNextQueueItem(p.ID(), 0, nil)
	if !ok {
		writeErr(w, http.StatusNotFound, fmt.Errorf("queue for zone %q is empty", p.ID()))
		return
	}
	resp, statusCode, err := s.startQueueItem(r.Context(), p, nextItem)
	if err != nil {
		writeErr(w, statusCode, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleGroup(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ZoneID            string `json:"zone_id"`
		CoordinatorZoneID string `json:"coordinator_zone_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ZoneID == "" || req.CoordinatorZoneID == "" {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("provide zone_id and coordinator_zone_id"))
		return
	}
	member, err := s.getZone(req.ZoneID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	coord, err := s.getZone(req.CoordinatorZoneID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	if member.ID() == coord.ID() {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("zone cannot group with itself"))
		return
	}
	mg, ok1 := member.(player.Groupable)
	cg, ok2 := coord.(player.Groupable)
	if !ok1 || !ok2 {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("both zones must support hardware grouping (Sonos S2)"))
		return
	}
	s.cancelRepeat(member.ID())
	if err := mg.JoinCoordinator(r.Context(), cg.CoordinatorUUID(), cg.BaseURL()); err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":         "grouped",
		"zone_id":        member.ID(),
		"coordinator_id": cg.CoordinatorUUID(),
		"with_zone_id":   coord.ID(),
	})
}

func (s *Server) handleUngroup(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ZoneID string `json:"zone_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ZoneID == "" {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("provide zone_id"))
		return
	}
	member, err := s.getZone(req.ZoneID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	mg, ok := member.(player.Groupable)
	if !ok {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("zone %q does not support hardware grouping", member.ID()))
		return
	}
	if err := mg.LeaveGroup(r.Context()); err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ungrouped", "zone_id": member.ID(), "coordinator_id": mg.UUID()})
}

func (s *Server) historyPath() string {
	if s.cfg.StateDir == "" {
		return ""
	}
	return filepath.Join(s.cfg.StateDir, "history.jsonl")
}

func (s *Server) appendHistoryEvent(ev api.HistoryEvent) {
	p := s.historyPath()
	if p == "" {
		return
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return
	}
	s.historyMu.Lock()
	defer s.historyMu.Unlock()
	_ = os.MkdirAll(filepath.Dir(p), 0o700)
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	_, _ = f.Write(append(raw, '\n'))
	_ = f.Close()
}

func (s *Server) handleHistory(w http.ResponseWriter, r *http.Request) {
	limit := 50
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	var events []api.HistoryEvent
	if p := s.historyPath(); p != "" {
		s.historyMu.Lock()
		f, err := os.Open(p)
		if err == nil {
			sc := bufio.NewScanner(f)
			for sc.Scan() {
				var ev api.HistoryEvent
				if json.Unmarshal(sc.Bytes(), &ev) == nil {
					events = append(events, ev)
				}
			}
			_ = f.Close()
		}
		s.historyMu.Unlock()
	}
	// Return newest first, capped to limit.
	for i, j := 0, len(events)-1; i < j; i, j = i+1, j-1 {
		events[i], events[j] = events[j], events[i]
	}
	if len(events) > limit {
		events = events[:limit]
	}
	writeJSON(w, http.StatusOK, map[string]any{"count": len(events), "events": events})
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
