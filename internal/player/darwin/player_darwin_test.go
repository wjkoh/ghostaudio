//go:build darwin

package darwin

import (
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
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

func writeSyntheticWAVWithRate(t *testing.T, path string, sampleRate int, durationSec float64) {
	t.Helper()
	const (
		channels   = 2
		bitsPerSmp = 24
	)
	bytesPerSmp := bitsPerSmp / 8
	numFrames := int(durationSec * float64(sampleRate))
	dataBytes := numFrames * channels * bytesPerSmp
	buf := make([]byte, 44+dataBytes)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(36+dataBytes))
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1)
	binary.LittleEndian.PutUint16(buf[22:24], channels)
	binary.LittleEndian.PutUint32(buf[24:28], uint32(sampleRate))
	binary.LittleEndian.PutUint32(buf[28:32], uint32(sampleRate*channels*bytesPerSmp))
	binary.LittleEndian.PutUint16(buf[32:34], uint16(channels*bytesPerSmp))
	binary.LittleEndian.PutUint16(buf[34:36], bitsPerSmp)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(dataBytes))
	for i := 0; i < numFrames; i++ {
		val := int32(math.Sin(2*math.Pi*440.0*float64(i)/float64(sampleRate)) * 4000000.0)
		off := 44 + i*6
		buf[off] = byte(val)
		buf[off+1] = byte(val >> 8)
		buf[off+2] = byte(val >> 16)
		buf[off+3] = byte(val)
		buf[off+4] = byte(val >> 8)
		buf[off+5] = byte(val >> 16)
	}
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestHighRes24Bit192kHzProbeAndSlice(t *testing.T) {
	tmp := t.TempDir()
	hiRes := filepath.Join(tmp, "master_24_192.wav")
	writeSyntheticWAVWithRate(t, hiRes, 192000, 1.5)

	info, err := ProbeFile(hiRes)
	if err != nil {
		t.Fatalf("ProbeFile 24/192 failed: %v", err)
	}
	if info.SampleRateHz != 192000 || info.BitDepth != 24 || info.Channels != 2 {
		t.Fatalf("unexpected 24/192 probe info: %+v", info)
	}

	sliced := filepath.Join(tmp, "master_slice.wav")
	if err := SliceClip(hiRes, sliced, 0.25, 1.0); err != nil {
		t.Fatalf("SliceClip 24/192 failed: %v", err)
	}
	sInfo, err := ProbeFile(sliced)
	if err != nil {
		t.Fatalf("ProbeFile sliced failed: %v", err)
	}
	if math.Abs(sInfo.DurationSec-0.75) > 0.05 {
		t.Fatalf("sliced duration = %.3f, want ~0.75", sInfo.DurationSec)
	}
}

func TestDarwinPlayerStateLifecycle(t *testing.T) {
	p, err := NewPlayer("", "")
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	defer p.Close()
	if p.ID() != "mac-local" || p.Name() != "Mac Local Speaker" || p.Kind() != "darwin" {
		t.Fatalf("unexpected defaults: id=%q name=%q kind=%q", p.ID(), p.Name(), p.Kind())
	}
	if err := p.Play(t.Context(), "/nonexistent/missing.wav", "Missing", 0); err == nil {
		t.Fatalf("expected Play error on missing file")
	}
	if err := p.Seek(t.Context(), 5.0); err == nil {
		t.Fatalf("expected Seek error when no file is loaded")
	}

	if err := p.SetVolume(t.Context(), 55); err != nil {
		t.Fatalf("SetVolume: %v", err)
	}
	if err := p.SetRate(t.Context(), 1.5); err != nil {
		t.Fatalf("SetRate: %v", err)
	}
	st, err := p.Status(t.Context())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.State != "STOPPED" || st.Volume != 55 || math.Abs(st.Rate-1.5) > 0.01 {
		t.Fatalf("unexpected player status: %+v", st)
	}
	if err := p.Pause(t.Context()); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if err := p.Resume(t.Context()); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if err := p.SetSleepTimer(t.Context(), 5*time.Minute); err != nil {
		t.Fatalf("SetSleepTimer: %v", err)
	}
	st2, err := p.Status(t.Context())
	if err != nil || st2.SleepTimerRemaining == "" {
		t.Fatalf("expected SleepTimerRemaining populated, got %+v (err=%v)", st2, err)
	}
	if err := p.SetSleepTimer(t.Context(), 0); err != nil {
		t.Fatalf("cancel sleep timer: %v", err)
	}
	if err := p.Stop(t.Context()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := SliceClip("in.wav", "out.wav", 5.0, 2.0); err == nil {
		t.Fatalf("expected error for inverted range")
	}
	if err := SliceClip("in.wav", "out.ogg", 0.0, 1.0); err == nil {
		t.Fatalf("expected error for unsupported extension")
	}
	if chs := ReadChapters("/nonexistent.m4b"); len(chs) != 0 {
		t.Fatalf("expected 0 chapters for missing file, got %d", len(chs))
	}
}
