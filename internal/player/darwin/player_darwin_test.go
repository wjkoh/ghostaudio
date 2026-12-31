//go:build darwin

package darwin

import (
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// writeSyntheticWAV generates a clean 16-bit stereo 48 kHz sine-wave WAV fixture
// inside t.TempDir() so macOS codec tests require zero external or copyrighted media.
func writeSyntheticWAV(t *testing.T, path string, durationSec float64) {
	t.Helper()
	const (
		sampleRate = 48000
		channels   = 2
		bitsPerSmp = 16
	)
	numFrames := int(durationSec * sampleRate)
	dataBytes := numFrames * channels * (bitsPerSmp / 8)

	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	// RIFF/WAVE header (44 bytes).
	header := make([]byte, 44)
	copy(header[0:4], "RIFF")
	binary.LittleEndian.PutUint32(header[4:8], uint32(36+dataBytes))
	copy(header[8:12], "WAVE")
	copy(header[12:16], "fmt ")
	binary.LittleEndian.PutUint32(header[16:20], 16)
	binary.LittleEndian.PutUint16(header[20:22], 1) // PCM
	binary.LittleEndian.PutUint16(header[22:24], channels)
	binary.LittleEndian.PutUint32(header[24:28], sampleRate)
	binary.LittleEndian.PutUint32(header[28:32], sampleRate*channels*(bitsPerSmp/8))
	binary.LittleEndian.PutUint16(header[32:34], channels*(bitsPerSmp/8))
	binary.LittleEndian.PutUint16(header[34:36], bitsPerSmp)
	copy(header[36:40], "data")
	binary.LittleEndian.PutUint32(header[40:44], uint32(dataBytes))
	if _, err := f.Write(header); err != nil {
		t.Fatal(err)
	}

	pcm := make([]byte, dataBytes)
	for i := 0; i < numFrames; i++ {
		val := int16(math.Sin(2*math.Pi*440.0*float64(i)/sampleRate) * 16000.0)
		off := i * 4
		binary.LittleEndian.PutUint16(pcm[off:off+2], uint16(val))
		binary.LittleEndian.PutUint16(pcm[off+2:off+4], uint16(val))
	}
	if _, err := f.Write(pcm); err != nil {
		t.Fatal(err)
	}
}

func TestProbeSliceAndSpeechTranscodeNativeMacOS(t *testing.T) {
	tmp := t.TempDir()
	srcWAV := filepath.Join(tmp, "sine.wav")
	writeSyntheticWAV(t, srcWAV, 4.0)

	info, err := ProbeFile(srcWAV)
	if err != nil {
		t.Fatalf("ProbeFile failed: %v", err)
	}
	if info.SampleRateHz != 48000 || info.Channels != 2 || info.BitDepth != 16 {
		t.Fatalf("unexpected probe info: %+v", info)
	}
	if math.Abs(info.DurationSec-4.0) > 0.05 {
		t.Fatalf("duration = %.3f, want ~4.0", info.DurationSec)
	}

	// Slice 1.5s WAV clip natively via ExtAudioFile.
	clipWAV := filepath.Join(tmp, "clip.wav")
	if err := SliceClip(srcWAV, clipWAV, 1.0, 2.5); err != nil {
		t.Fatalf("SliceClip WAV failed: %v", err)
	}
	clipInfo, err := ProbeFile(clipWAV)
	if err != nil {
		t.Fatalf("ProbeFile(clip.wav) failed: %v", err)
	}
	if math.Abs(clipInfo.DurationSec-1.5) > 0.05 {
		t.Fatalf("WAV clip duration = %.3f, want ~1.5", clipInfo.DurationSec)
	}

	// Slice 1.5s M4A clip natively via AVFoundation / ExtAudioFile.
	clipM4A := filepath.Join(tmp, "clip.m4a")
	if err := SliceClip(srcWAV, clipM4A, 0.5, 2.0); err != nil {
		t.Fatalf("SliceClip M4A failed: %v", err)
	}
	m4aInfo, err := ProbeFile(clipM4A)
	if err != nil {
		t.Fatalf("ProbeFile(clip.m4a) failed: %v", err)
	}
	if math.Abs(m4aInfo.DurationSec-1.5) > 0.15 {
		t.Fatalf("M4A clip duration = %.3f, want ~1.5", m4aInfo.DurationSec)
	}

	// Transcode to compact 16 kHz mono AAC for Gemini Transcribe 1 uploads.
	speechM4A := filepath.Join(tmp, "speech16k.m4a")
	if err := TranscodeSpeech16kMonoAAC(srcWAV, speechM4A, 0.0, 2.0); err != nil {
		t.Fatalf("TranscodeSpeech16kMonoAAC failed: %v", err)
	}
	spInfo, err := ProbeFile(speechM4A)
	if err != nil {
		t.Fatalf("ProbeFile(speech16k.m4a) failed: %v", err)
	}
	if spInfo.SampleRateHz != 16000 || spInfo.Channels != 1 {
		t.Fatalf("unexpected speech transcode format: %+v", spInfo)
	}
}

func TestRingBufferStressUnderGC(t *testing.T) {
	doneGC := make(chan struct{})
	go func() {
		for {
			select {
			case <-doneGC:
				return
			default:
				runtime.GC()
			}
		}
	}()
	defer close(doneGC)

	if _, err := RingBufferStressTest(200000, 512); err != nil {
		t.Fatalf("RingBufferStressTest failed: %v", err)
	}
}

func TestListOutputDevicesDoesNotCrash(t *testing.T) {
	_ = ListOutputDevices()
}
