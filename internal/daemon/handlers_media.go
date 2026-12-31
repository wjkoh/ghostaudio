package daemon

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/wjkoh/ghostaudio/internal/podcasts/opml"
	"github.com/wjkoh/ghostaudio/internal/podcasts/rss"
	"github.com/wjkoh/ghostaudio/internal/store"
	"github.com/wjkoh/ghostaudio/internal/transcribe"
	"github.com/wjkoh/ghostaudio/internal/youtube"
)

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

func (s *Server) handleStageYT(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL        string `json:"url"`
		StagingDir string `json:"staging_dir"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.URL) == "" {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("provide url"))
		return
	}
	stagingRoot := strings.TrimSpace(req.StagingDir)
	if stagingRoot == "" {
		stagingRoot = filepath.Join(s.cfg.StateDir, "staging")
	}
	if s.cfg.IsExcludedPath(stagingRoot) {
		writeErr(w, http.StatusForbidden, fmt.Errorf("staging_dir is inside excluded_roots"))
		return
	}
	res, err := youtube.Stage(r.Context(), s.cfg, req.URL, stagingRoot)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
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
