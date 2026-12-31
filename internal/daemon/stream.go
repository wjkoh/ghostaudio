package daemon

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/wjkoh/ghostaudio/internal/config"
)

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
