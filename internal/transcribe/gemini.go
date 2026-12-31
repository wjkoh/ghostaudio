package transcribe

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wjkoh/ghostaudio/internal/player/darwin"
)

const (
	DefaultGeminiBaseURL = "https://generativelanguage.googleapis.com"
	DefaultGeminiModel   = "gemini-transcribe-1"
)

// GeminiClient implements Transcriber using pure Go HTTP against Gemini
// Transcribe 1 with 16 kHz mono AAC compression, Files API upload, mandatory
// remote file deletion, and exponential retry on HTTP 429 and 503.
type GeminiClient struct {
	APIKey         string
	BaseURL        string
	Model          string
	HTTP           *http.Client
	SkipTranscode  bool // for tests passing tiny fixtures directly
	RetryBaseDelay time.Duration
}

// NewGeminiClient creates a Gemini Transcribe 1 client with sane defaults.
func NewGeminiClient(apiKey string) *GeminiClient {
	return &GeminiClient{
		APIKey:         apiKey,
		BaseURL:        DefaultGeminiBaseURL,
		Model:          DefaultGeminiModel,
		HTTP:           &http.Client{Timeout: 5 * time.Minute},
		RetryBaseDelay: 500 * time.Millisecond,
	}
}

func (g *GeminiClient) Name() string { return g.Model }

// TranscribeFile compresses audio to compact 16 kHz mono AAC, uploads via the
// Gemini Files API, invokes gemini-transcribe-1 for timestamped JSON segments,
// and always deletes the uploaded remote file on return.
func (g *GeminiClient) TranscribeFile(ctx context.Context, audioPath string, opts Options) ([]Segment, error) {
	if strings.TrimSpace(g.APIKey) == "" {
		return nil, fmt.Errorf("Gemini API key is empty")
	}

	uploadPath := audioPath
	mimeType := "audio/mp4"
	if !g.SkipTranscode {
		info, err := darwin.ProbeFile(audioPath)
		if err == nil && info.DurationSec > 0 {
			tmpDir, err := os.MkdirTemp("", "ghostaudio-gemini-*")
			if err == nil {
				defer os.RemoveAll(tmpDir)
				compact := filepath.Join(tmpDir, "speech_16k.m4a")
				if err := darwin.TranscodeSpeech16kMonoAAC(audioPath, compact, 0, info.DurationSec); err == nil {
					uploadPath = compact
				}
			}
		}
	}

	fileName, fileURI, err := g.uploadFile(ctx, uploadPath, mimeType)
	if err != nil {
		return nil, err
	}
	defer func() {
		delCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = g.deleteFile(delCtx, fileName)
	}()

	return g.generateTranscript(ctx, fileURI, mimeType, opts)
}

func (g *GeminiClient) baseURL() string {
	if g.BaseURL != "" {
		return strings.TrimRight(g.BaseURL, "/")
	}
	return DefaultGeminiBaseURL
}

func (g *GeminiClient) modelName() string {
	if g.Model != "" {
		return g.Model
	}
	return DefaultGeminiModel
}

func (g *GeminiClient) httpClient() *http.Client {
	if g.HTTP != nil {
		return g.HTTP
	}
	return http.DefaultClient
}

func (g *GeminiClient) doWithRetry(ctx context.Context, makeReq func() (*http.Request, error)) ([]byte, error) {
	delay := g.RetryBaseDelay
	if delay <= 0 {
		delay = 500 * time.Millisecond
	}
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(delay):
				delay *= 2
			}
		}
		req, err := makeReq()
		if err != nil {
			return nil, err
		}
		resp, err := g.httpClient().Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return body, nil
		}
		lastErr = fmt.Errorf("gemini HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusServiceUnavailable {
			return nil, lastErr
		}
	}
	return nil, lastErr
}

func (g *GeminiClient) uploadFile(ctx context.Context, path, mimeType string) (name string, uri string, err error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", "", err
	}
	endpoint := fmt.Sprintf("%s/upload/v1beta/files?uploadType=media&key=%s", g.baseURL(), g.APIKey)
	respBody, err := g.doWithRetry(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", mimeType)
		req.Header.Set("X-Goog-Upload-Protocol", "raw")
		return req, nil
	})
	if err != nil {
		return "", "", fmt.Errorf("gemini files upload: %w", err)
	}
	var parsed struct {
		File struct {
			Name string `json:"name"`
			URI  string `json:"uri"`
		} `json:"file"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return "", "", fmt.Errorf("decode gemini upload response: %w", err)
	}
	if parsed.File.Name == "" || parsed.File.URI == "" {
		return "", "", fmt.Errorf("gemini upload missing file name or uri")
	}
	return parsed.File.Name, parsed.File.URI, nil
}

func (g *GeminiClient) deleteFile(ctx context.Context, fileName string) error {
	if fileName == "" {
		return nil
	}
	endpoint := fmt.Sprintf("%s/v1beta/%s?key=%s", g.baseURL(), strings.TrimPrefix(fileName, "/"), g.APIKey)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return err
	}
	resp, err := g.httpClient().Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return nil
}

func (g *GeminiClient) generateTranscript(ctx context.Context, fileURI, mimeType string, opts Options) ([]Segment, error) {
	prompt := "Transcribe this audio accurately preserving exact original language and code-switching. Return strictly a JSON array of objects with keys start_sec (number), end_sec (number), speaker (string), and text (string)."
	if opts.LanguageHint != "" {
		prompt += " Primary language hint: " + opts.LanguageHint + "."
	}
	if len(opts.Vocabulary) > 0 {
		prompt += " Vocabulary terms: " + strings.Join(opts.Vocabulary, ", ") + "."
	}

	payload := map[string]any{
		"contents": []map[string]any{
			{
				"parts": []map[string]any{
					{"fileData": map[string]string{"mimeType": mimeType, "fileUri": fileURI}},
					{"text": prompt},
				},
			},
		},
		"generationConfig": map[string]any{
			"responseMimeType": "application/json",
		},
	}
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	endpoint := fmt.Sprintf("%s/v1beta/models/%s:generateContent?key=%s", g.baseURL(), g.modelName(), g.APIKey)
	respBody, err := g.doWithRetry(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(rawPayload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	})
	if err != nil {
		return nil, fmt.Errorf("gemini transcribe: %w", err)
	}

	var resp struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(respBody, &resp); err != nil {
		return nil, fmt.Errorf("decode gemini response: %w", err)
	}
	if len(resp.Candidates) == 0 || len(resp.Candidates[0].Content.Parts) == 0 {
		return nil, fmt.Errorf("gemini returned empty transcript candidates")
	}

	text := strings.TrimSpace(resp.Candidates[0].Content.Parts[0].Text)
	var segments []Segment
	if err := json.Unmarshal([]byte(text), &segments); err != nil {
		return nil, fmt.Errorf("parse transcript JSON segments: %w", err)
	}
	return segments, nil
}
