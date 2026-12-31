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
	"strconv"
	"strings"
	"time"

	"github.com/wjkoh/ghostaudio/internal/api"
	"github.com/wjkoh/ghostaudio/internal/codec"
)

const (
	DefaultGeminiBaseURL = "https://generativelanguage.googleapis.com"
	DefaultGeminiModel   = "gemini-transcribe-1"
	DefaultMaxChunkSec   = 15 * 60.0 // 15-minute chunks keep uploads tiny and timestamps exact
)

// GeminiClient implements Transcriber using pure Go HTTP against Google's
// Gemini Transcribe 1 Interactions API with native 16 kHz mono AAC compression,
// chapter-aware chunking for multi-hour audiobooks, Files API ACTIVE polling,
// mandatory remote file deletion, and exponential retry on HTTP 429 and 503.
type GeminiClient struct {
	APIKey         string
	BaseURL        string
	Model          string
	HTTP           *http.Client
	Codec          codec.Codec
	SkipTranscode  bool // for tests passing tiny fixtures directly
	MaxChunkSec    float64
	RetryBaseDelay time.Duration
	PollInterval   time.Duration
}

// NewGeminiClient creates a Gemini Transcribe 1 client with sane defaults.
func NewGeminiClient(apiKey string) *GeminiClient {
	return &GeminiClient{
		APIKey:         apiKey,
		BaseURL:        DefaultGeminiBaseURL,
		Model:          DefaultGeminiModel,
		HTTP:           &http.Client{Timeout: 10 * time.Minute},
		Codec:          codec.Default(),
		MaxChunkSec:    DefaultMaxChunkSec,
		RetryBaseDelay: 500 * time.Millisecond,
		PollInterval:   1 * time.Second,
	}
}

func (g *GeminiClient) audioCodec() codec.Codec {
	if g.Codec != nil {
		return g.Codec
	}
	return codec.Default()
}

func (g *GeminiClient) Name() string { return g.modelName() }

type timeChunk struct {
	StartSec float64
	EndSec   float64
}

// TranscribeFile compresses audio to compact 16 kHz mono AAC in chapter-aware
// windows (<= 15 minutes each), uploads via the Gemini Files API, invokes
// gemini-transcribe-1 via /v1beta/interactions with word-level timestamps,
// groups words into natural sentence segments, and always deletes every
// uploaded remote file immediately after transcription.
func (g *GeminiClient) TranscribeFile(ctx context.Context, audioPath string, opts Options) ([]Segment, error) {
	if strings.TrimSpace(g.APIKey) == "" {
		return nil, fmt.Errorf("Gemini API key is empty")
	}

	if g.SkipTranscode {
		return g.transcribeUploadedFile(ctx, audioPath, "audio/mp4", 0, 0, opts)
	}

	ac := g.audioCodec()
	info, probeErr := ac.ProbeFile(audioPath)
	if probeErr != nil || info.DurationSec <= 0 {
		return g.transcribeUploadedFile(ctx, audioPath, guessAudioMIME(audioPath), 0, 0, opts)
	}

	var chapters []api.Chapter
	ext := strings.ToLower(filepath.Ext(audioPath))
	if ext == ".m4b" || ext == ".m4a" {
		chapters = ac.ReadChapters(audioPath)
	}
	chunks := planChunks(info.DurationSec, chapters, g.maxChunkSec())

	tmpDir, err := os.MkdirTemp("", "ghostaudio-gemini-*")
	if err != nil {
		return nil, fmt.Errorf("create transcribe scratch dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	var allSegments []Segment
	for i, ch := range chunks {
		compact := filepath.Join(tmpDir, fmt.Sprintf("chunk_%03d.m4a", i))
		uploadPath := audioPath
		mimeType := guessAudioMIME(audioPath)
		if err := ac.TranscodeSpeech16kMonoAAC(audioPath, compact, ch.StartSec, ch.EndSec); err == nil {
			uploadPath = compact
			mimeType = "audio/mp4"
		} else if len(chunks) > 1 {
			return nil, fmt.Errorf("transcode chunk %d [%.1f..%.1f]: %w", i, ch.StartSec, ch.EndSec, err)
		}

		segs, err := g.transcribeUploadedFile(ctx, uploadPath, mimeType, ch.StartSec, ch.EndSec-ch.StartSec, opts)
		_ = os.Remove(compact)
		if err != nil {
			return nil, fmt.Errorf("transcribe chunk %d [%.1f..%.1f]: %w", i, ch.StartSec, ch.EndSec, err)
		}
		allSegments = append(allSegments, segs...)
	}
	return allSegments, nil
}

func (g *GeminiClient) transcribeUploadedFile(ctx context.Context, uploadPath, mimeType string, offsetSec, chunkDurSec float64, opts Options) ([]Segment, error) {
	fileName, fileURI, state, err := g.uploadFile(ctx, uploadPath, mimeType)
	if err != nil {
		return nil, err
	}
	defer func() {
		delCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = g.deleteFile(delCtx, fileName)
	}()

	if state != "" && state != "ACTIVE" {
		if err := g.waitFileActive(ctx, fileName); err != nil {
			return nil, err
		}
	}

	segs, err := g.runInteraction(ctx, fileURI, mimeType, chunkDurSec, opts)
	if err != nil {
		return nil, err
	}
	if offsetSec > 0 {
		for i := range segs {
			segs[i].StartSec += offsetSec
			segs[i].EndSec += offsetSec
		}
	}
	return segs, nil
}

func planChunks(durationSec float64, chapters []api.Chapter, maxChunkSec float64) []timeChunk {
	if durationSec <= 0 {
		return nil
	}
	if maxChunkSec <= 0 || durationSec <= maxChunkSec {
		return []timeChunk{{StartSec: 0, EndSec: durationSec}}
	}

	// Build normalized intervals from chapters when they cover the file cleanly.
	var spans []timeChunk
	if len(chapters) > 0 {
		cursor := 0.0
		for _, ch := range chapters {
			start := ch.StartSec
			end := ch.EndSec
			if start < cursor {
				start = cursor
			}
			if end > durationSec {
				end = durationSec
			}
			if start > cursor+1.0 {
				spans = append(spans, timeChunk{StartSec: cursor, EndSec: start})
			}
			if end > start {
				spans = append(spans, timeChunk{StartSec: start, EndSec: end})
				cursor = end
			}
		}
		if cursor < durationSec-0.5 {
			spans = append(spans, timeChunk{StartSec: cursor, EndSec: durationSec})
		}
	}
	if len(spans) == 0 {
		spans = []timeChunk{{StartSec: 0, EndSec: durationSec}}
	}

	// Split any span exceeding maxChunkSec, then pack adjacent small spans up to maxChunkSec.
	var bounded []timeChunk
	for _, sp := range spans {
		for s := sp.StartSec; s < sp.EndSec; s += maxChunkSec {
			e := s + maxChunkSec
			if e > sp.EndSec {
				e = sp.EndSec
			}
			if e-s >= 0.05 {
				bounded = append(bounded, timeChunk{StartSec: s, EndSec: e})
			} else if len(bounded) > 0 {
				bounded[len(bounded)-1].EndSec = e
			}
		}
	}

	var merged []timeChunk
	for _, b := range bounded {
		if len(merged) == 0 {
			merged = append(merged, b)
			continue
		}
		last := &merged[len(merged)-1]
		if b.EndSec-last.StartSec <= maxChunkSec {
			last.EndSec = b.EndSec
		} else {
			merged = append(merged, b)
		}
	}
	return merged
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

func (g *GeminiClient) maxChunkSec() float64 {
	if g.MaxChunkSec > 0 {
		return g.MaxChunkSec
	}
	return DefaultMaxChunkSec
}

func (g *GeminiClient) pollInterval() time.Duration {
	if g.PollInterval > 0 {
		return g.PollInterval
	}
	return 1 * time.Second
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
		req.Header.Set("x-goog-api-key", g.APIKey)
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

func (g *GeminiClient) uploadFile(ctx context.Context, path, mimeType string) (name, uri, state string, err error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", "", "", err
	}
	endpoint := fmt.Sprintf("%s/upload/v1beta/files?uploadType=media", g.baseURL())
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
		return "", "", "", fmt.Errorf("gemini files upload: %w", err)
	}
	var parsed struct {
		File struct {
			Name  string `json:"name"`
			URI   string `json:"uri"`
			State string `json:"state"`
		} `json:"file"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return "", "", "", fmt.Errorf("decode gemini upload response: %w", err)
	}
	if parsed.File.Name == "" || parsed.File.URI == "" {
		return "", "", "", fmt.Errorf("gemini upload missing file name or uri")
	}
	return parsed.File.Name, parsed.File.URI, parsed.File.State, nil
}

func (g *GeminiClient) waitFileActive(ctx context.Context, fileName string) error {
	endpoint := fmt.Sprintf("%s/v1beta/%s", g.baseURL(), strings.TrimPrefix(fileName, "/"))
	deadline := time.Now().Add(2 * time.Minute)
	for {
		respBody, err := g.doWithRetry(ctx, func() (*http.Request, error) {
			return http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		})
		if err != nil {
			return fmt.Errorf("poll gemini file state: %w", err)
		}
		var parsed struct {
			State string `json:"state"`
		}
		if err := json.Unmarshal(respBody, &parsed); err != nil {
			return fmt.Errorf("decode gemini file state: %w", err)
		}
		switch parsed.State {
		case "ACTIVE", "":
			return nil
		case "FAILED":
			return fmt.Errorf("gemini file %s failed processing", fileName)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for gemini file %s to become ACTIVE (last state=%s)", fileName, parsed.State)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(g.pollInterval()):
		}
	}
}

func (g *GeminiClient) deleteFile(ctx context.Context, fileName string) error {
	if fileName == "" {
		return nil
	}
	endpoint := fmt.Sprintf("%s/v1beta/%s", g.baseURL(), strings.TrimPrefix(fileName, "/"))
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("x-goog-api-key", g.APIKey)
	resp, err := g.httpClient().Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return nil
}

type wordAnnotation struct {
	Type         string `json:"type"`
	Text         string `json:"text"`
	StartOffset  string `json:"start_offset"`
	EndOffset    string `json:"end_offset"`
	Speaker      string `json:"speaker"`
	LanguageCode string `json:"language_code"`
}

type interactionResponse struct {
	ID         string `json:"id"`
	Status     string `json:"status"`
	OutputText string `json:"output_text"`
	Error      *struct {
		Message string `json:"message"`
		Code    string `json:"code"`
	} `json:"error,omitempty"`
	Steps []struct {
		Type    string `json:"type"`
		Content []struct {
			Type        string           `json:"type"`
			Text        string           `json:"text"`
			Annotations []wordAnnotation `json:"annotations"`
		} `json:"content"`
	} `json:"steps"`
	Outputs []wordAnnotation `json:"outputs"`
}

func (g *GeminiClient) runInteraction(ctx context.Context, fileURI, mimeType string, chunkDurSec float64, opts Options) ([]Segment, error) {
	transcriptionCfg := map[string]any{
		"mode":                    map[string]any{"type": "verbatim"},
		"timestamp_granularities": []string{"word"},
	}
	payload := map[string]any{
		"model": g.modelName(),
		"input": []map[string]any{
			{
				"type":      "audio",
				"uri":       fileURI,
				"mime_type": mimeType,
			},
		},
		"generation_config": map[string]any{
			"transcription_config": transcriptionCfg,
		},
	}
	if chunkDurSec > 5*60 {
		payload["background"] = true
	}

	rawPayload, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	endpoint := fmt.Sprintf("%s/v1beta/interactions", g.baseURL())
	respBody, err := g.doWithRetry(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(rawPayload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	})
	if err != nil {
		return nil, fmt.Errorf("gemini transcribe interaction: %w", err)
	}

	var ir interactionResponse
	if err := json.Unmarshal(respBody, &ir); err != nil {
		return nil, fmt.Errorf("decode gemini interaction response: %w", err)
	}

	for ir.Status == "in_progress" || ir.Status == "queued" || ir.Status == "pending" {
		if ir.ID == "" {
			return nil, fmt.Errorf("gemini interaction status %q missing interaction id", ir.Status)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(g.pollInterval()):
		}
		pollURL := fmt.Sprintf("%s/v1beta/interactions/%s", g.baseURL(), ir.ID)
		pollBody, err := g.doWithRetry(ctx, func() (*http.Request, error) {
			return http.NewRequestWithContext(ctx, http.MethodGet, pollURL, nil)
		})
		if err != nil {
			return nil, fmt.Errorf("poll gemini interaction %s: %w", ir.ID, err)
		}
		ir = interactionResponse{}
		if err := json.Unmarshal(pollBody, &ir); err != nil {
			return nil, fmt.Errorf("decode polled gemini interaction: %w", err)
		}
	}

	if ir.Status == "failed" || ir.Error != nil {
		msg := "unknown error"
		if ir.Error != nil && ir.Error.Message != "" {
			msg = ir.Error.Message
		}
		return nil, fmt.Errorf("gemini interaction failed: %s", msg)
	}

	return extractSegmentsFromInteraction(ir, chunkDurSec), nil
}

func extractSegmentsFromInteraction(ir interactionResponse, fallbackDurSec float64) []Segment {
	var words []wordAnnotation
	var fallbackTexts []string

	for _, step := range ir.Steps {
		for _, c := range step.Content {
			if strings.TrimSpace(c.Text) != "" {
				fallbackTexts = append(fallbackTexts, strings.TrimSpace(c.Text))
			}
			for _, a := range c.Annotations {
				if a.Type == "word_info" && strings.TrimSpace(a.Text) != "" {
					words = append(words, a)
				}
			}
		}
	}
	if len(words) == 0 {
		for _, o := range ir.Outputs {
			if o.Type == "word_info" && strings.TrimSpace(o.Text) != "" {
				words = append(words, o)
			} else if o.Type == "text" && strings.TrimSpace(o.Text) != "" {
				fallbackTexts = append(fallbackTexts, strings.TrimSpace(o.Text))
			}
		}
	}

	if len(words) > 0 {
		return groupWordsIntoSegments(words)
	}

	fullText := strings.TrimSpace(ir.OutputText)
	if fullText == "" && len(fallbackTexts) > 0 {
		fullText = strings.Join(fallbackTexts, " ")
	}
	if fullText == "" {
		return nil
	}
	end := fallbackDurSec
	if end <= 0 {
		end = 1.0
	}
	return []Segment{{
		StartSec: 0,
		EndSec:   end,
		Text:     fullText,
	}}
}

func groupWordsIntoSegments(words []wordAnnotation) []Segment {
	var segs []Segment
	var curWords []string
	var curStart, curEnd float64
	var curSpeaker string

	flush := func() {
		if len(curWords) == 0 {
			return
		}
		text := strings.TrimSpace(strings.Join(curWords, " "))
		if text != "" {
			if curEnd <= curStart {
				curEnd = curStart + 0.5
			}
			segs = append(segs, Segment{
				StartSec: curStart,
				EndSec:   curEnd,
				Speaker:  curSpeaker,
				Text:     text,
			})
		}
		curWords = nil
		curStart = 0
		curEnd = 0
		curSpeaker = ""
	}

	for _, w := range words {
		tok := strings.TrimSpace(w.Text)
		if tok == "" {
			continue
		}
		ws := parseOffsetSeconds(w.StartOffset)
		we := parseOffsetSeconds(w.EndOffset)
		if we < ws {
			we = ws
		}

		if len(curWords) > 0 {
			pause := ws - curEnd
			speakerChanged := w.Speaker != "" && curSpeaker != "" && w.Speaker != curSpeaker
			tooLong := (we-curStart) >= 12.0 || len(curWords) >= 24
			if speakerChanged || pause > 1.8 || tooLong {
				flush()
			}
		}

		if len(curWords) == 0 {
			curStart = ws
			curSpeaker = w.Speaker
		}
		curWords = append(curWords, tok)
		if we > curEnd {
			curEnd = we
		}

		if endsSentence(tok) && (len(curWords) >= 4 || (curEnd-curStart) >= 3.0) {
			flush()
		}
	}
	flush()
	return segs
}

func endsSentence(tok string) bool {
	if tok == "" {
		return false
	}
	for _, suf := range []string{".", "?", "!", "。", "？", "！"} {
		if strings.HasSuffix(tok, suf) {
			return true
		}
	}
	return false
}

func parseOffsetSeconds(s string) float64 {
	clean := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s), "s"))
	v, err := strconv.ParseFloat(clean, 64)
	if err != nil || v < 0 {
		return 0
	}
	return v
}

func guessAudioMIME(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp3":
		return "audio/mpeg"
	case ".flac":
		return "audio/flac"
	case ".wav":
		return "audio/wav"
	default:
		return "audio/mp4"
	}
}
