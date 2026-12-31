package rss

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wjkoh/ghostaudio/internal/transcribe"
)

// FetchEpisodeResult describes a downloaded podcast audio episode and any
// free Podcasting 2.0 transcript segments fetched alongside it.
type FetchEpisodeResult struct {
	AudioPath        string               `json:"audio_path"`
	TranscriptSource string               `json:"transcript_source,omitempty"`
	Segments         []transcribe.Segment `json:"segments,omitempty"`
	SizeBytes        int64                `json:"size_bytes"`
}

const maxEpisodeDownloadBytes = 1 << 30 // 1 GiB safety cap against runaway streams

// FetchEpisode downloads a podcast enclosure URL (MP3/M4A/WAV/FLAC) into
// destDir via streaming HTTP without buffering the whole file in memory, and
// optionally fetches and parses a Podcasting 2.0 VTT/SRT transcript URL.
func FetchEpisode(ctx context.Context, httpClient *http.Client, enclosureURL, showTitle, epTitle, transcriptURL, destDir string) (FetchEpisodeResult, error) {
	if strings.TrimSpace(enclosureURL) == "" {
		return FetchEpisodeResult{}, fmt.Errorf("enclosure_url is empty")
	}
	u, err := url.Parse(enclosureURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return FetchEpisodeResult{}, fmt.Errorf("unsupported enclosure_url %q", enclosureURL)
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Minute}
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return FetchEpisodeResult{}, err
	}

	// Reuse previously downloaded episode if the deterministic URL-hashed file already exists.
	for _, candExt := range []string{".mp3", ".m4a", ".m4b", ".wav", ".flac"} {
		cand := filepath.Join(destDir, buildEpisodeFilename(showTitle, epTitle, enclosureURL, candExt))
		if st, statErr := os.Stat(cand); statErr == nil && !st.IsDir() && st.Size() > 0 {
			res := FetchEpisodeResult{AudioPath: cand, SizeBytes: st.Size()}
			if strings.TrimSpace(transcriptURL) != "" {
				if segs, err := FetchTranscript(ctx, httpClient, transcriptURL); err == nil && len(segs) > 0 {
					res.TranscriptSource = "rss"
					res.Segments = segs
				}
			}
			return res, nil
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, enclosureURL, nil)
	if err != nil {
		return FetchEpisodeResult{}, err
	}
	req.Header.Set("User-Agent", "GhostAudio/0.2")

	resp, err := httpClient.Do(req)
	if err != nil {
		return FetchEpisodeResult{}, fmt.Errorf("download episode: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return FetchEpisodeResult{}, fmt.Errorf("download episode HTTP %d", resp.StatusCode)
	}

	finalPath := u.Path
	if resp.Request != nil && resp.Request.URL != nil && resp.Request.URL.Path != "" {
		finalPath = resp.Request.URL.Path
	}
	ext := audioExtFromURLOrMIME(finalPath, resp.Header.Get("Content-Type"))
	fileName := buildEpisodeFilename(showTitle, epTitle, enclosureURL, ext)
	outPath := filepath.Join(destDir, fileName)
	tmpPath := outPath + ".part"

	f, err := os.Create(tmpPath)
	if err != nil {
		return FetchEpisodeResult{}, err
	}
	n, copyErr := io.Copy(f, io.LimitReader(resp.Body, maxEpisodeDownloadBytes))
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(tmpPath)
		return FetchEpisodeResult{}, fmt.Errorf("write episode audio: %w", copyErr)
	}
	if closeErr != nil {
		_ = os.Remove(tmpPath)
		return FetchEpisodeResult{}, closeErr
	}
	if n == 0 {
		_ = os.Remove(tmpPath)
		return FetchEpisodeResult{}, fmt.Errorf("downloaded episode was empty")
	}
	if err := os.Rename(tmpPath, outPath); err != nil {
		_ = os.Remove(tmpPath)
		return FetchEpisodeResult{}, err
	}

	res := FetchEpisodeResult{
		AudioPath: outPath,
		SizeBytes: n,
	}

	if strings.TrimSpace(transcriptURL) != "" {
		if segs, err := FetchTranscript(ctx, httpClient, transcriptURL); err == nil && len(segs) > 0 {
			res.TranscriptSource = "rss"
			res.Segments = segs
		}
	}
	return res, nil
}

// FetchTranscript downloads and parses a Podcasting 2.0 WebVTT or SRT transcript.
func FetchTranscript(ctx context.Context, httpClient *http.Client, transcriptURL string) ([]transcribe.Segment, error) {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, transcriptURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("fetch transcript HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 25*1024*1024))
	if err != nil {
		return nil, err
	}
	return ParseVTTOrSRT(string(raw)), nil
}

func audioExtFromURLOrMIME(urlPath, contentType string) string {
	ext := strings.ToLower(filepath.Ext(urlPath))
	switch ext {
	case ".mp3", ".m4a", ".m4b", ".wav", ".flac":
		return ext
	}
	ct := strings.ToLower(contentType)
	switch {
	case strings.Contains(ct, "mp4"), strings.Contains(ct, "aac"), strings.Contains(ct, "m4a"):
		return ".m4a"
	case strings.Contains(ct, "wav"):
		return ".wav"
	case strings.Contains(ct, "flac"):
		return ".flac"
	default:
		return ".mp3"
	}
}

func buildEpisodeFilename(showTitle, epTitle, enclosureURL, ext string) string {
	sum := sha256.Sum256([]byte(enclosureURL))
	shortHash := hex.EncodeToString(sum[:4])

	var parts []string
	if s := sanitizeFilename(showTitle); s != "" {
		parts = append(parts, s)
	}
	if e := sanitizeFilename(epTitle); e != "" {
		parts = append(parts, e)
	}
	base := strings.Join(parts, " - ")
	if base == "" {
		base = "episode"
	}
	if len([]rune(base)) > 96 {
		base = string([]rune(base)[:96])
	}
	return fmt.Sprintf("%s-%s%s", strings.TrimSpace(base), shortHash, ext)
}

func sanitizeFilename(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '/', '\\', ':', '*', '?', '"', '<', '>', '|', '\n', '\r', '\t':
			b.WriteByte(' ')
		default:
			b.WriteRune(r)
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}
