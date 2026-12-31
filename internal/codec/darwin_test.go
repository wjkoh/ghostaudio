//go:build darwin

package codec

import "testing"

func TestDarwinCodecDefaultErrorHandling(t *testing.T) {
	c := Default()
	if _, err := c.ProbeFile("/nonexistent/missing.wav"); err == nil {
		t.Fatalf("expected error probing nonexistent file")
	}
	if chs := c.ReadChapters("/nonexistent/missing.m4b"); len(chs) != 0 {
		t.Fatalf("expected 0 chapters for missing file, got %d", len(chs))
	}
	if err := c.SliceClip("/nonexistent/in.wav", "/tmp/out.wav", 2.0, 1.0); err == nil {
		t.Fatalf("expected error for invalid clip range")
	}
}
