//go:build darwin

package codec

import (
	"github.com/wjkoh/ghostaudio/internal/api"
	"github.com/wjkoh/ghostaudio/internal/player/darwin"
)

// Darwin implements Codec using native macOS AudioToolbox and AVFoundation.
type Darwin struct{}

// Default returns the native macOS Codec implementation.
func Default() Codec { return Darwin{} }

func (Darwin) ProbeFile(path string) (AudioInfo, error) {
	info, err := darwin.ProbeFile(path)
	if err != nil {
		return AudioInfo{}, err
	}
	return AudioInfo{
		Codec:        info.Codec,
		SampleRateHz: info.SampleRateHz,
		BitDepth:     info.BitDepth,
		Channels:     info.Channels,
		DurationSec:  info.DurationSec,
	}, nil
}

func (Darwin) ReadChapters(path string) []api.Chapter {
	return darwin.ReadChapters(path)
}

func (Darwin) SliceClip(inPath, outPath string, startSec, endSec float64) error {
	return darwin.SliceClip(inPath, outPath, startSec, endSec)
}

func (Darwin) TranscodeSpeech16kMonoAAC(inPath, outPath string, startSec, endSec float64) error {
	return darwin.TranscodeSpeech16kMonoAAC(inPath, outPath, startSec, endSec)
}
