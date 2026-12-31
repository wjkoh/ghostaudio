package youtube

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/wjkoh/ghostaudio/internal/api"
	"github.com/wjkoh/ghostaudio/internal/config"
	"github.com/wjkoh/ghostaudio/internal/podcasts/rss"
	"github.com/wjkoh/ghostaudio/internal/transcribe"
)

// InfoMetadata captures YouTube metadata and chapters extracted from yt-dlp .info.json.
type InfoMetadata struct {
	ID          string        `json:"id"`
	Title       string        `json:"title"`
	Channel     string        `json:"channel"`
	UploadDate  string        `json:"upload_date"`
	WebpageURL  string        `json:"webpage_url"`
	DurationSec float64       `json:"duration"`
	Chapters    []api.Chapter `json:"chapters"`
}

// FetchResult describes the downloaded M4A file, chapters, and parsed Tier 1 captions.
type FetchResult struct {
	AudioPath string               `json:"audio_path"`
	InfoPath  string               `json:"info_path,omitempty"`
	Metadata  InfoMetadata         `json:"metadata"`
	Segments  []transcribe.Segment `json:"segments,omitempty"`
}

// StageResult describes metadata and captions staged outside library roots for
// pre-ingestion review and fact-checking before downloading audio.
type StageResult struct {
	Dir            string               `json:"dir"`
	InfoPath       string               `json:"info_path,omitempty"`
	TranscriptPath string               `json:"transcript_path,omitempty"`
	Language       string               `json:"language"`
	Metadata       InfoMetadata         `json:"metadata"`
	Segments       []transcribe.Segment `json:"segments,omitempty"`
	CharCount      int                  `json:"char_count"`
}

// Stage fetches only metadata (.info.json) and single-language captions into
// stagingRoot/<videoID>/ without downloading audio into library roots, writing
// a plain-text transcript.txt ready for review and fact-checking.
func Stage(ctx context.Context, cfg config.Config, videoURL, stagingRoot string) (StageResult, error) {
	ytdlp, err := cfg.ResolveHelper("yt-dlp")
	if err != nil {
		return StageResult{}, err
	}
	if err := os.MkdirAll(stagingRoot, 0o755); err != nil {
		return StageResult{}, err
	}

	infoTemplate := filepath.Join(stagingRoot, "%(id)s", "%(id)s.%(ext)s")
	args := []string{
		"--skip-download",
		"--no-simulate",
		"--no-playlist",
		"--write-info-json",
		"--print", "id",
		"-o", infoTemplate,
		videoURL,
	}
	out, err := exec.CommandContext(ctx, ytdlp, args...).CombinedOutput()
	if err != nil {
		return StageResult{}, fmt.Errorf("yt-dlp stage failed: %w\n%s", err, string(out))
	}

	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	videoID := ""
	for i := len(lines) - 1; i >= 0; i-- {
		cand := strings.TrimSpace(lines[i])
		if cand != "" && !strings.ContainsAny(cand, " \t/\\") {
			videoID = cand
			break
		}
	}
	if videoID == "" {
		return StageResult{}, fmt.Errorf("yt-dlp did not report a video ID:\n%s", string(out))
	}

	dir := filepath.Join(stagingRoot, videoID)
	stem := filepath.Join(dir, videoID)
	infoPath := stem + ".info.json"
	res := StageResult{Dir: dir}
	if meta, err := ParseInfoJSON(infoPath); err == nil {
		res.InfoPath = infoPath
		res.Metadata = meta
	}

	subLang := preferredSubLang(infoPath)
	res.Language = subLang
	res.Segments = loadSubtitleSidecars(stem+".m4a", stem)
	if len(res.Segments) == 0 {
		subArgs := []string{
			"--skip-download",
			"--no-playlist",
			"--write-subs",
			"--write-auto-subs",
			"--sub-langs", subLang,
			"--sub-format", "json3/vtt",
			"--ignore-errors",
			"-o", stem + ".%(ext)s",
			videoURL,
		}
		_ = exec.CommandContext(ctx, ytdlp, subArgs...).Run()
		res.Segments = loadSubtitleSidecars(stem+".m4a", stem)
	}

	if len(res.Segments) > 0 {
		var b strings.Builder
		for i, seg := range res.Segments {
			if i > 0 {
				b.WriteByte(' ')
			}
			b.WriteString(seg.Text)
		}
		plain := b.String()
		transcriptPath := filepath.Join(dir, "transcript.txt")
		if err := os.WriteFile(transcriptPath, []byte(plain), 0o644); err == nil {
			res.TranscriptPath = transcriptPath
			res.CharCount = len(plain)
		}
	}
	return res, nil
}

// LoadSubtitleSidecars parses any .json3 or .vtt subtitle sidecar sitting next
// to audioPath so catalog scans automatically hydrate searchable transcripts.
func LoadSubtitleSidecars(audioPath string) []transcribe.Segment {
	stem := strings.TrimSuffix(audioPath, filepath.Ext(audioPath))
	return loadSubtitleSidecars(audioPath, stem)
}

// Fetch downloads native M4A audio plus .info.json chapters and single-language
// captions via PATH-first yt-dlp without requiring ffmpeg in the ghostaudio flake
// closure. Subtitle fetches run as a best-effort second pass targeting the video's
// original language so YouTube HTTP 429 rate limits on auto-translated tracks
// never abort the audio download.
func Fetch(ctx context.Context, cfg config.Config, videoURL, destDir string) (FetchResult, error) {
	ytdlp, err := cfg.ResolveHelper("yt-dlp")
	if err != nil {
		return FetchResult{}, err
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return FetchResult{}, err
	}

	outTemplate := filepath.Join(destDir, "%(channel)s - %(title)s [%(id)s].%(ext)s")
	args := []string{
		"-f", "bestaudio[ext=m4a]/bestaudio",
		"--no-playlist",
		"--write-info-json",
		"--print", "after_move:filepath",
		"-o", outTemplate,
		videoURL,
	}
	cmd := exec.CommandContext(ctx, ytdlp, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return FetchResult{}, fmt.Errorf("yt-dlp failed: %w\n%s", err, string(out))
	}

	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	audioPath := ""
	for i := len(lines) - 1; i >= 0; i-- {
		cand := strings.TrimSpace(lines[i])
		if cand != "" {
			if _, statErr := os.Stat(cand); statErr == nil {
				audioPath = cand
				break
			}
		}
	}
	if audioPath == "" {
		return FetchResult{}, fmt.Errorf("yt-dlp did not produce an output file:\n%s", string(out))
	}

	stem := strings.TrimSuffix(audioPath, filepath.Ext(audioPath))
	res := FetchResult{AudioPath: audioPath}

	infoPath := stem + ".info.json"
	if meta, err := ParseInfoJSON(infoPath); err == nil {
		res.InfoPath = infoPath
		res.Metadata = meta
	}

	res.Segments = loadSubtitleSidecars(audioPath, stem)
	if len(res.Segments) == 0 {
		subLang := preferredSubLang(infoPath)
		subArgs := []string{
			"--skip-download",
			"--no-playlist",
			"--write-subs",
			"--write-auto-subs",
			"--sub-langs", subLang,
			"--sub-format", "json3/vtt",
			"--ignore-errors",
			"-o", stem + ".%(ext)s",
			videoURL,
		}
		// Best-effort: never fail the audio download if YouTube rate-limits captions.
		_ = exec.CommandContext(ctx, ytdlp, subArgs...).Run()
		res.Segments = loadSubtitleSidecars(audioPath, stem)
	}
	return res, nil
}

func loadSubtitleSidecars(audioPath, stem string) []transcribe.Segment {
	// Load best available Tier 1 subtitle sidecar (.json3 preferred, then .vtt).
	// Use ReadDir prefix matching instead of filepath.Glob because YouTube filenames
	// contain literal square brackets like "[videoID]" which Glob treats as character classes.
	var sidecars []string
	baseStem := filepath.Base(stem)
	if entries, err := os.ReadDir(filepath.Dir(audioPath)); err == nil {
		for _, ent := range entries {
			if ent.IsDir() {
				continue
			}
			if strings.HasPrefix(ent.Name(), baseStem+".") {
				sidecars = append(sidecars, filepath.Join(filepath.Dir(audioPath), ent.Name()))
			}
		}
	}
	for _, m := range sidecars {
		if strings.HasSuffix(strings.ToLower(m), ".json3") {
			if raw, err := os.ReadFile(m); err == nil {
				if segs, err := ParseJSON3(raw); err == nil && len(segs) > 0 {
					return segs
				}
			}
		}
	}
	for _, m := range sidecars {
		if strings.HasSuffix(strings.ToLower(m), ".vtt") {
			if raw, err := os.ReadFile(m); err == nil {
				if segs := rss.ParseVTTOrSRT(string(raw)); len(segs) > 0 {
					return segs
				}
			}
		}
	}
	return nil
}

// preferredSubLang selects a single original subtitle language from yt-dlp's
// .info.json so yt-dlp does not trigger YouTube HTTP 429 rate limits by
// requesting multiple auto-translated caption tracks.
func preferredSubLang(infoPath string) string {
	raw, err := os.ReadFile(infoPath)
	if err != nil {
		return "en"
	}
	var doc struct {
		Language          string                     `json:"language"`
		Subtitles         map[string]json.RawMessage `json:"subtitles"`
		AutomaticCaptions map[string]json.RawMessage `json:"automatic_captions"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "en"
	}
	if lang := normalizeSubLang(doc.Language); lang != "" {
		return lang
	}
	for k := range doc.AutomaticCaptions {
		if strings.HasSuffix(strings.ToLower(k), "-orig") {
			if lang := normalizeSubLang(strings.TrimSuffix(k, "-orig")); lang != "" {
				return lang
			}
		}
	}
	for _, candidate := range []string{"en", "ko"} {
		if _, ok := doc.Subtitles[candidate]; ok {
			return candidate
		}
	}
	for _, candidate := range []string{"en", "ko"} {
		if _, ok := doc.AutomaticCaptions[candidate]; ok {
			return candidate
		}
	}
	return "en"
}

func normalizeSubLang(lang string) string {
	s := strings.TrimSpace(strings.ToLower(lang))
	if s == "" {
		return ""
	}
	if idx := strings.IndexAny(s, "-_"); idx > 0 {
		s = s[:idx]
	}
	for _, r := range s {
		if r < 'a' || r > 'z' {
			return ""
		}
	}
	return s
}

// ParseInfoJSON extracts metadata and embedded YouTube chapter markers from a
// yt-dlp .info.json sidecar without requiring ffmpeg chapter muxing.
func ParseInfoJSON(path string) (InfoMetadata, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return InfoMetadata{}, err
	}
	var doc struct {
		ID         string  `json:"id"`
		Title      string  `json:"title"`
		Channel    string  `json:"channel"`
		Uploader   string  `json:"uploader"`
		UploadDate string  `json:"upload_date"`
		WebpageURL string  `json:"webpage_url"`
		Duration   float64 `json:"duration"`
		Chapters   []struct {
			Title     string  `json:"title"`
			StartTime float64 `json:"start_time"`
			EndTime   float64 `json:"end_time"`
		} `json:"chapters"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return InfoMetadata{}, err
	}
	chName := doc.Channel
	if chName == "" {
		chName = doc.Uploader
	}
	chapters := make([]api.Chapter, 0, len(doc.Chapters))
	for i, ch := range doc.Chapters {
		chapters = append(chapters, api.Chapter{
			Index:    i + 1,
			Title:    strings.TrimSpace(ch.Title),
			StartSec: ch.StartTime,
			EndSec:   ch.EndTime,
		})
	}
	return InfoMetadata{
		ID:          doc.ID,
		Title:       doc.Title,
		Channel:     chName,
		UploadDate:  doc.UploadDate,
		WebpageURL:  doc.WebpageURL,
		DurationSec: doc.Duration,
		Chapters:    chapters,
	}, nil
}

// ParseJSON3 parses YouTube JSON3 caption events into timestamped Segments.
func ParseJSON3(raw []byte) ([]transcribe.Segment, error) {
	var doc struct {
		Events []struct {
			TStartMs    int64 `json:"tStartMs"`
			DDurationMs int64 `json:"dDurationMs"`
			Segs        []struct {
				UTF8 string `json:"utf8"`
			} `json:"segs"`
		} `json:"events"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	var out []transcribe.Segment
	for _, ev := range doc.Events {
		if len(ev.Segs) == 0 {
			continue
		}
		var b strings.Builder
		for _, sg := range ev.Segs {
			b.WriteString(sg.UTF8)
		}
		text := strings.Join(strings.Fields(b.String()), " ")
		if text == "" {
			continue
		}
		start := float64(ev.TStartMs) / 1000.0
		dur := float64(ev.DDurationMs) / 1000.0
		if dur <= 0 {
			dur = 2.0
		}
		out = append(out, transcribe.Segment{
			StartSec: start,
			EndSec:   start + dur,
			Text:     text,
		})
	}
	return out, nil
}
