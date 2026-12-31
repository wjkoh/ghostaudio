package library

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/wjkoh/ghostaudio/internal/api"
	"github.com/wjkoh/ghostaudio/internal/codec"
	"github.com/wjkoh/ghostaudio/internal/config"
)

// Catalog holds indexed local consumed media items with thread-safe search and lookup.
type Catalog struct {
	cfg   config.Config
	codec codec.Codec
	mu    sync.RWMutex
	items map[string]api.MediaItem
}

// NewCatalog creates an empty catalog bound to cfg using the platform default Codec.
func NewCatalog(cfg config.Config) *Catalog {
	return NewCatalogWithCodec(cfg, codec.Default())
}

// NewCatalogWithCodec creates a catalog backed by a caller-supplied Codec.
func NewCatalogWithCodec(cfg config.Config, c codec.Codec) *Catalog {
	if c == nil {
		c = codec.Default()
	}
	return &Catalog{
		cfg:   cfg,
		codec: c,
		items: make(map[string]api.MediaItem),
	}
}

// Scan walks configured LibraryRoots and read-only MastersRoots, skipping any
// ExcludedRoots and hidden dotfiles, and probes audio metadata natively.
func (c *Catalog) Scan() (int, error) {
	found := make(map[string]api.MediaItem)

	scanRoot := func(root string, isMaster bool) {
		if root == "" {
			return
		}
		if _, err := os.Stat(root); err != nil {
			return
		}
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			base := d.Name()
			if strings.HasPrefix(base, ".") {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if c.cfg.IsExcludedPath(path) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				return nil
			}
			ext := strings.ToLower(filepath.Ext(base))
			if !isSupportedAudioExt(ext) {
				return nil
			}
			item, ok := c.inspectFile(path, root, isMaster)
			if ok {
				found[item.ID] = item
			}
			return nil
		})
	}

	for _, root := range c.cfg.LibraryRoots {
		scanRoot(root, false)
	}
	for _, root := range c.cfg.MastersRoots {
		scanRoot(root, true)
	}

	c.mu.Lock()
	c.items = found
	c.mu.Unlock()
	return len(found), nil
}

func (c *Catalog) inspectFile(path, root string, isMaster bool) (api.MediaItem, bool) {
	stat, err := os.Stat(path)
	if err != nil || stat.IsDir() {
		return api.MediaItem{}, false
	}

	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	id := stableMediaID(abs)

	info, err := c.codec.ProbeFile(abs)
	if err != nil {
		return api.MediaItem{}, false
	}

	ext := strings.ToLower(filepath.Ext(abs))
	if ext == ".flac" && info.BitDepth == 0 {
		if bd := readFLACBitDepth(abs); bd > 0 {
			info.BitDepth = bd
		}
	}

	sourceType := classifySource(abs, root, isMaster, ext)
	title := strings.TrimSuffix(filepath.Base(abs), filepath.Ext(abs))
	album, artist := inferAlbumArtist(abs, root)

	var chapters []api.Chapter
	if ext == ".m4b" || ext == ".m4a" {
		chapters = c.codec.ReadChapters(abs)
	}

	sonosOK := !isMaster && info.SampleRateHz > 0 && info.SampleRateHz <= 48000 && info.BitDepth <= 24

	return api.MediaItem{
		ID:               id,
		SourceType:       sourceType,
		Path:             abs,
		Title:            title,
		Artist:           artist,
		Album:            album,
		Codec:            info.Codec,
		SampleRateHz:     info.SampleRateHz,
		BitDepth:         info.BitDepth,
		Channels:         info.Channels,
		DurationSec:      info.DurationSec,
		FileSizeBytes:    stat.Size(),
		SonosCompatible:  sonosOK,
		TranscriptStatus: "none",
		Chapters:         chapters,
	}, true
}

// Get returns one catalog item by media ID.
func (c *Catalog) Get(id string) (api.MediaItem, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	item, ok := c.items[id]
	return item, ok
}

// SetTranscriptStatus updates the cached transcript_status for a catalog item.
func (c *Catalog) SetTranscriptStatus(id, status string) {
	if id == "" || status == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if item, ok := c.items[id]; ok {
		item.TranscriptStatus = status
		c.items[id] = item
	}
}

// List returns all cataloged media items sorted by title.
func (c *Catalog) List() []api.MediaItem {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]api.MediaItem, 0, len(c.items))
	for _, it := range c.items {
		out = append(out, it)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SourceType != out[j].SourceType {
			return out[i].SourceType < out[j].SourceType
		}
		return out[i].Title < out[j].Title
	})
	return out
}

// Search filters the catalog by query substring, optional sourceType, and optional Sonos compatibility.
func (c *Catalog) Search(query, sourceType string, sonosOnly bool, limit int) []api.MediaItem {
	q := strings.ToLower(strings.TrimSpace(query))
	st := strings.ToLower(strings.TrimSpace(sourceType))
	if limit <= 0 {
		limit = 25
	}

	all := c.List()
	var out []api.MediaItem
	for _, it := range all {
		if st != "" && it.SourceType != st {
			continue
		}
		if sonosOnly && !it.SonosCompatible {
			continue
		}
		if q != "" {
			haystack := strings.ToLower(it.Title + " " + it.Artist + " " + it.Album + " " + filepath.Base(it.Path))
			if !strings.Contains(haystack, q) {
				continue
			}
		}
		out = append(out, it)
		if len(out) >= limit {
			break
		}
	}
	return out
}

func isSupportedAudioExt(ext string) bool {
	switch ext {
	case ".flac", ".m4a", ".m4b", ".mp3", ".wav", ".aiff":
		return true
	default:
		return false
	}
}

func stableMediaID(absPath string) string {
	sum := sha256.Sum256([]byte(absPath))
	return hex.EncodeToString(sum[:8])
}

func classifySource(absPath, root string, isMaster bool, ext string) string {
	if isMaster {
		return "master"
	}
	rel, err := filepath.Rel(root, absPath)
	if err == nil {
		lower := strings.ToLower(rel)
		switch {
		case strings.HasPrefix(lower, "audiobooks/") || ext == ".m4b":
			return "audiobook"
		case strings.HasPrefix(lower, "podcasts/"):
			return "podcast"
		case strings.HasPrefix(lower, "youtube/"):
			return "youtube"
		}
	}
	if ext == ".m4b" {
		return "audiobook"
	}
	return "music"
}

func inferAlbumArtist(absPath, root string) (album, artist string) {
	dir := filepath.Dir(absPath)
	if dir == root {
		return "", ""
	}
	folder := filepath.Base(dir)
	if parts := strings.SplitN(folder, " - ", 2); len(parts) == 2 {
		return strings.TrimSpace(parts[1]), strings.TrimSpace(parts[0])
	}
	return folder, ""
}

// readFLACBitDepth parses the 34-byte FLAC STREAMINFO metadata block directly
// when ExtAudioFile omits bits-per-sample for compressed FLAC streams.
func readFLACBitDepth(path string) int {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	var hdr [26]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return 0
	}
	if string(hdr[0:4]) != "fLaC" {
		return 0
	}
	// Byte 4 lower 7 bits = block type (0 = STREAMINFO).
	if (hdr[4] & 0x7f) != 0 {
		return 0
	}
	// STREAMINFO starts at byte 8; bits-per-sample-minus-1 is 5 bits spanning
	// bytes 20 (bit 0) and 21 (bits 7..4).
	bpsMinus1 := ((int(hdr[20]) & 0x01) << 4) | ((int(hdr[21]) >> 4) & 0x0f)
	return bpsMinus1 + 1
}
