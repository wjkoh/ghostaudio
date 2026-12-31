package codec

import "github.com/wjkoh/ghostaudio/internal/api"

// AudioInfo holds decoded stream metadata probed from a local audio file.
type AudioInfo struct {
	Codec        string
	SampleRateHz int
	BitDepth     int
	Channels     int
	DurationSec  float64
}

// Codec abstracts platform-specific audio probing, chapter reading, clip
// slicing, and speech transcoding so higher-level packages (library,
// transcribe, mcpserver) remain OS-agnostic and trivially mockable.
type Codec interface {
	ProbeFile(path string) (AudioInfo, error)
	ReadChapters(path string) []api.Chapter
	SliceClip(inPath, outPath string, startSec, endSec float64) error
	TranscodeSpeech16kMonoAAC(inPath, outPath string, startSec, endSec float64) error
}
