//go:build darwin

package darwin

/*
#cgo LDFLAGS: -framework AudioToolbox -framework CoreAudio -framework CoreFoundation -framework Foundation -framework AVFoundation -framework CoreMedia
#include "engine_darwin.h"
#include "chapters_darwin.h"
#include "ringbuf.h"
#include <stdlib.h>
*/
import "C"

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/wjkoh/ghostaudio/internal/api"
)

// AudioInfo holds native macOS ExtAudioFile stream metadata.
type AudioInfo struct {
	Codec        string
	SampleRateHz int
	BitDepth     int
	Channels     int
	DurationSec  float64
}

// OutputDevice describes one macOS CoreAudio output endpoint.
type OutputDevice struct {
	UID       string `json:"uid"`
	Name      string `json:"name"`
	DeviceID  uint32 `json:"device_id"`
	IsDefault bool   `json:"is_default"`
}

// ProbeFile inspects any FLAC, MP3, M4A, M4B, AAC, ALAC, WAV, or AIFF file
// natively via macOS AudioToolbox ExtAudioFile without spawning ffprobe.
func ProbeFile(path string) (AudioInfo, error) {
	cPath := C.CString(path)
	defer C.free(unsafe.Pointer(cPath))

	var info C.ga_audio_info
	if rc := C.ga_probe_file(cPath, &info); rc != 0 {
		return AudioInfo{}, fmt.Errorf("ExtAudioFile probe failed for %s: OSStatus %d", path, int(rc))
	}
	return AudioInfo{
		Codec:        C.GoString(&info.codec[0]),
		SampleRateHz: int(info.sample_rate_hz),
		BitDepth:     int(info.bit_depth),
		Channels:     int(info.channels),
		DurationSec:  float64(info.duration_sec),
	}, nil
}

// ReadChapters reads timed chapter markers from M4B or chaptered M4A files
// natively via AVFoundation AVAsset.
func ReadChapters(path string) []api.Chapter {
	cPath := C.CString(path)
	defer C.free(unsafe.Pointer(cPath))

	const maxChapters = 256
	var raw [maxChapters]C.ga_chapter
	n := int(C.ga_read_chapters(cPath, &raw[0], maxChapters))
	if n <= 0 {
		return nil
	}
	out := make([]api.Chapter, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, api.Chapter{
			Index:    i + 1,
			Title:    C.GoString(&raw[i].title[0]),
			StartSec: float64(raw[i].start_sec),
			EndSec:   float64(raw[i].end_sec),
		})
	}
	return out
}

// ListOutputDevices enumerates available CoreAudio output devices on macOS.
func ListOutputDevices() []OutputDevice {
	const maxDevices = 32
	var raw [maxDevices]C.ga_output_device
	n := int(C.ga_list_output_devices(&raw[0], maxDevices))
	out := make([]OutputDevice, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, OutputDevice{
			UID:       C.GoString(&raw[i].uid[0]),
			Name:      C.GoString(&raw[i].name[0]),
			DeviceID:  uint32(raw[i].device_id),
			IsDefault: raw[i].is_default != 0,
		})
	}
	return out
}

// SliceClip slices [startSec, endSec] from any supported audio file into outPath
// (.wav or .m4a) natively via macOS AudioToolbox / AVFoundation with zero ffmpeg.
func SliceClip(inPath, outPath string, startSec, endSec float64) error {
	if endSec <= startSec {
		return fmt.Errorf("end_sec %.2f must be greater than start_sec %.2f", endSec, startSec)
	}
	cIn := C.CString(inPath)
	cOut := C.CString(outPath)
	defer C.free(unsafe.Pointer(cIn))
	defer C.free(unsafe.Pointer(cOut))

	switch strings.ToLower(filepath.Ext(outPath)) {
	case ".wav":
		if rc := C.ga_slice_clip_wav(cIn, cOut, C.double(startSec), C.double(endSec)); rc != 0 {
			return fmt.Errorf("ExtAudioFile WAV slice failed: OSStatus %d", int(rc))
		}
		return nil
	case ".m4a":
		// Try AVAssetExportSession first for container sources, fall back to
		// ExtAudioFile AAC encoding (covers FLAC -> M4A seamlessly).
		if rc := C.ga_export_clip_m4a(cIn, cOut, C.double(startSec), C.double(endSec)); rc == 0 {
			return nil
		}
		if rc := C.ga_slice_clip_aac(cIn, cOut, C.double(startSec), C.double(endSec), 44100, 2); rc != 0 {
			return fmt.Errorf("ExtAudioFile M4A slice failed: OSStatus %d", int(rc))
		}
		return nil
	default:
		return fmt.Errorf("unsupported clip output format %q (supported: .m4a, .wav)", filepath.Ext(outPath))
	}
}

// TranscodeSpeech16kMonoAAC compresses an audio file into 16 kHz mono AAC (.m4a)
// natively via ExtAudioFile for fast, compact Gemini Transcribe 1 Files API uploads.
func TranscodeSpeech16kMonoAAC(inPath, outPath string, startSec, endSec float64) error {
	cIn := C.CString(inPath)
	cOut := C.CString(outPath)
	defer C.free(unsafe.Pointer(cIn))
	defer C.free(unsafe.Pointer(cOut))
	if rc := C.ga_slice_clip_aac(cIn, cOut, C.double(startSec), C.double(endSec), 16000, 1); rc != 0 {
		return fmt.Errorf("speech 16k mono AAC transcode failed: OSStatus %d", int(rc))
	}
	return nil
}

// Player implements player.ZonePlayer for local macOS CoreAudio output.
type Player struct {
	mu          sync.Mutex
	eng         *C.ga_engine
	id          string
	name        string
	activeTitle string
	activePath  string
	sleepUntil  time.Time
	sleepTimer  *time.Timer
}

// NewPlayer allocates a CoreAudio playback engine backed by a lock-free C ring buffer.
func NewPlayer(id, name string) (*Player, error) {
	eng := C.ga_engine_new()
	if eng == nil {
		return nil, fmt.Errorf("failed to initialize darwin CoreAudio engine")
	}
	if id == "" {
		id = "mac-local"
	}
	if name == "" {
		name = "Mac Local Speaker"
	}
	return &Player{
		eng:  eng,
		id:   id,
		name: name,
	}, nil
}

// Close stops playback and frees CoreAudio resources.
func (p *Player) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sleepTimer != nil {
		p.sleepTimer.Stop()
		p.sleepTimer = nil
	}
	if p.eng != nil {
		C.ga_engine_free(p.eng)
		p.eng = nil
	}
}

func (p *Player) ID() string   { return p.id }
func (p *Player) Name() string { return p.name }
func (p *Player) Kind() string { return "darwin" }

func (p *Player) Play(_ context.Context, path string, title string, startSec float64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.eng == nil {
		return fmt.Errorf("player closed")
	}
	cPath := C.CString(path)
	defer C.free(unsafe.Pointer(cPath))
	if rc := C.ga_engine_play(p.eng, cPath, C.double(startSec)); rc != 0 {
		return fmt.Errorf("CoreAudio play %s failed: code %d", path, int(rc))
	}
	p.activePath = path
	p.activeTitle = title
	return nil
}

func (p *Player) Pause(_ context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.eng == nil {
		return fmt.Errorf("player closed")
	}
	C.ga_engine_pause(p.eng)
	return nil
}

func (p *Player) Resume(_ context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.eng == nil {
		return fmt.Errorf("player closed")
	}
	C.ga_engine_resume(p.eng)
	return nil
}

func (p *Player) Stop(_ context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.eng == nil {
		return fmt.Errorf("player closed")
	}
	C.ga_engine_stop(p.eng)
	p.activePath = ""
	p.activeTitle = ""
	return nil
}

func (p *Player) Seek(_ context.Context, sec float64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.eng == nil {
		return fmt.Errorf("player closed")
	}
	if rc := C.ga_engine_seek(p.eng, C.double(sec)); rc != 0 {
		return fmt.Errorf("CoreAudio seek failed: code %d", int(rc))
	}
	return nil
}

func (p *Player) SetVolume(_ context.Context, volume int) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.eng == nil {
		return fmt.Errorf("player closed")
	}
	v := float32(volume) / 100.0
	C.ga_engine_set_volume(p.eng, C.float(v))
	return nil
}

func (p *Player) SetRate(_ context.Context, rate float64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.eng == nil {
		return fmt.Errorf("player closed")
	}
	C.ga_engine_set_rate(p.eng, C.float(rate))
	return nil
}

func (p *Player) SetSleepTimer(_ context.Context, d time.Duration) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sleepTimer != nil {
		p.sleepTimer.Stop()
		p.sleepTimer = nil
	}
	if d <= 0 {
		p.sleepUntil = time.Time{}
		return nil
	}
	p.sleepUntil = time.Now().Add(d)
	p.sleepTimer = time.AfterFunc(d, func() {
		_ = p.Pause(context.Background())
	})
	return nil
}

func (p *Player) Status(_ context.Context) (api.ZoneStatus, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.eng == nil {
		return api.ZoneStatus{}, fmt.Errorf("player closed")
	}
	var st C.int
	var pos, dur C.double
	var vol, rate C.float
	C.ga_engine_get_state(p.eng, &st, &pos, &dur, &vol, &rate)

	stateStr := "STOPPED"
	switch int(st) {
	case 1:
		stateStr = "PLAYING"
	case 2:
		stateStr = "PAUSED"
	}

	var sleepRem string
	if !p.sleepUntil.IsZero() {
		if rem := time.Until(p.sleepUntil); rem > 0 {
			sleepRem = rem.Truncate(time.Second).String()
		}
	}

	return api.ZoneStatus{
		ZoneID:              p.id,
		Name:                p.name,
		Kind:                "darwin",
		State:               stateStr,
		Title:               p.activeTitle,
		PositionSec:         float64(pos),
		DurationSec:         float64(dur),
		Volume:              int(math.Round(float64(vol) * 100.0)),
		Rate:                float64(rate),
		SleepTimerRemaining: sleepRem,
	}, nil
}

// RingBufferStressTest exercises the lock-free C SPSC ring buffer concurrently
// and returns the observed underrun count.
func RingBufferStressTest(totalSamples int, chunkSize int) (int, error) {
	var rb C.ga_ringbuf
	if rc := C.ga_rb_init(&rb, 1<<14); rc != 0 {
		return 0, fmt.Errorf("rb_init failed: %d", int(rc))
	}
	defer C.ga_rb_free(&rb)

	done := make(chan error, 1)
	go func() {
		src := make([]C.float, chunkSize)
		for i := range src {
			src[i] = C.float(i)
		}
		written := 0
		for written < totalSamples {
			n := chunkSize
			if totalSamples-written < n {
				n = totalSamples - written
			}
			w := int(C.ga_rb_write(&rb, &src[0], C.size_t(n)))
			written += w
			if w == 0 {
				time.Sleep(100 * time.Microsecond)
			}
		}
		done <- nil
	}()

	dst := make([]C.float, chunkSize)
	read := 0
	for read < totalSamples {
		n := chunkSize
		if totalSamples-read < n {
			n = totalSamples - read
		}
		r := int(C.ga_rb_read(&rb, &dst[0], C.size_t(n)))
		read += r
		if r == 0 {
			time.Sleep(50 * time.Microsecond)
		}
	}
	if err := <-done; err != nil {
		return 0, err
	}
	return int(C.ga_rb_underruns(&rb)), nil
}
