package library

import (
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/wjkoh/ghostaudio/internal/config"
)

func writeTinyWAV(t *testing.T, path string, sampleRate int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	numFrames := sampleRate / 2
	dataBytes := numFrames * 4
	buf := make([]byte, 44+dataBytes)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(36+dataBytes))
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1)
	binary.LittleEndian.PutUint16(buf[22:24], 2)
	binary.LittleEndian.PutUint32(buf[24:28], uint32(sampleRate))
	binary.LittleEndian.PutUint32(buf[28:32], uint32(sampleRate*4))
	binary.LittleEndian.PutUint16(buf[32:34], 4)
	binary.LittleEndian.PutUint16(buf[34:36], 16)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(dataBytes))
	for i := 0; i < numFrames; i++ {
		v := uint16(int16(math.Sin(2*math.Pi*440*float64(i)/float64(sampleRate)) * 8000))
		binary.LittleEndian.PutUint16(buf[44+i*4:], v)
		binary.LittleEndian.PutUint16(buf[44+i*4+2:], v)
	}
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCatalogScanSearchAndExclusions(t *testing.T) {
	tmp := t.TempDir()
	libRoot := filepath.Join(tmp, "library")
	mastersRoot := filepath.Join(tmp, "masters")
	excludedRoot := filepath.Join(libRoot, "private")

	writeTinyWAV(t, filepath.Join(libRoot, "music", "Alice Quartet - Nocturne", "01_Opening.wav"), 48000)
	writeTinyWAV(t, filepath.Join(mastersRoot, "Alice Quartet - Nocturne", "01_Opening_HiRes.wav"), 96000)
	writeTinyWAV(t, filepath.Join(excludedRoot, "secret.wav"), 48000)

	cfg := config.Default()
	cfg.LibraryRoots = []string{libRoot}
	cfg.MastersRoots = []string{mastersRoot}
	cfg.ExcludedRoots = []string{excludedRoot}

	cat := NewCatalog(cfg)
	n, err := cat.Scan()
	if err != nil {
		t.Fatalf("Scan error: %v", err)
	}
	if n != 2 {
		t.Fatalf("scanned %d items, want 2 (excluded file must be skipped)", n)
	}

	sonosOnly := cat.Search("Nocturne", "", true, 10)
	if len(sonosOnly) != 1 || sonosOnly[0].SampleRateHz != 48000 {
		t.Fatalf("expected 1 Sonos-compatible 48kHz track, got: %+v", sonosOnly)
	}
	masters := cat.Search("HiRes", "master", false, 10)
	if len(masters) != 1 || masters[0].SonosCompatible {
		t.Fatalf("expected 1 non-Sonos hi-res master, got: %+v", masters)
	}
}
