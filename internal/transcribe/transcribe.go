package transcribe

import "context"

// Segment represents one timestamped transcript span ready for SQLite FTS5 indexing.
type Segment struct {
	StartSec float64 `json:"start_sec"`
	EndSec   float64 `json:"end_sec"`
	Speaker  string  `json:"speaker,omitempty"`
	Text     string  `json:"text"`
}

// Options configures optional speech-to-text hints such as language and vocabulary biasing.
type Options struct {
	LanguageHint string
	Vocabulary   []string
	Diarize      bool
}

// Transcriber abstracts speech-to-text backends so Tier 2 defaults cleanly to
// pure-Go Gemini Transcribe 1 with zero local GGML model weight footprint.
type Transcriber interface {
	Name() string
	TranscribeFile(ctx context.Context, audioPath string, opts Options) ([]Segment, error)
}
