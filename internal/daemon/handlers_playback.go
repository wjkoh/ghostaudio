package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"time"

	"github.com/wjkoh/ghostaudio/internal/config"
	"github.com/wjkoh/ghostaudio/internal/player"
	"github.com/wjkoh/ghostaudio/internal/player/sonos"
)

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
	lanPlayer, isLAN := p.(player.LANStreamer)
	if isLAN {
		if !s.cfg.SonosEnabled {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("sonos LAN media streaming is disabled"))
			return
		}
		token, err := s.RegisterStream(mediaID, targetPath)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		lanIP, err := sonos.LocalIPForSpeaker(lanPlayer.SpeakerHost())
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
	if isLAN {
		lanPlayer.SetActiveMedia(mediaID, title, artist, playURI)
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
