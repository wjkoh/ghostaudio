package api

import "time"

// ZoneStatus represents the live transport and acoustic state of one playback zone.
type ZoneStatus struct {
	ZoneID              string  `json:"zone_id"`
	Name                string  `json:"name"`
	Kind                string  `json:"kind"` // "darwin" or "sonos"
	State               string  `json:"state"`
	MediaID             string  `json:"media_id,omitempty"`
	Title               string  `json:"title,omitempty"`
	Artist              string  `json:"artist,omitempty"`
	Chapter             string  `json:"chapter,omitempty"`
	PositionSec         float64 `json:"position_sec"`
	DurationSec         float64 `json:"duration_sec"`
	Volume              int     `json:"volume"`
	Muted               bool    `json:"muted"`
	Rate                float64 `json:"rate"`
	RepeatPass          int     `json:"repeat_pass,omitempty"`
	RepeatTotal         int     `json:"repeat_total,omitempty"`
	RepeatQueue         bool    `json:"repeat_queue,omitempty"`
	QueueLen            int     `json:"queue_len,omitempty"`
	SleepTimerRemaining string  `json:"sleep_timer_remaining,omitempty"`
	CoordinatorID       string  `json:"coordinator_id,omitempty"`
}

// QueueItem represents one queued track waiting to play on a zone.
type QueueItem struct {
	MediaID  string  `json:"media_id,omitempty"`
	Path     string  `json:"path,omitempty"`
	Title    string  `json:"title,omitempty"`
	Artist   string  `json:"artist,omitempty"`
	StartSec float64 `json:"start_sec,omitempty"`
	Repeat   int     `json:"repeat,omitempty"`
}

// HistoryEvent records a completed or interrupted playback session.
type HistoryEvent struct {
	CompletedAt time.Time `json:"completed_at"`
	EventType   string    `json:"event_type,omitempty"` // "completed" (default) or "interrupted"
	Reason      string    `json:"reason,omitempty"`
	ZoneID      string    `json:"zone_id"`
	MediaID     string    `json:"media_id,omitempty"`
	Title       string    `json:"title"`
	Artist      string    `json:"artist,omitempty"`
	PositionSec float64   `json:"position_sec,omitempty"`
	Passes      int       `json:"passes"`
	RepeatTotal int       `json:"repeat_total,omitempty"`
	DurationSec float64   `json:"duration_sec,omitempty"`
}

// Chapter represents one timed chapter inside an M4B audiobook or chaptered M4A.
type Chapter struct {
	Index    int     `json:"index"`
	Title    string  `json:"title"`
	StartSec float64 `json:"start_sec"`
	EndSec   float64 `json:"end_sec"`
}

// MediaItem describes a cataloged local FLAC, hi-res master, M4B, podcast, or YouTube track.
type MediaItem struct {
	ID               string    `json:"id"`
	SourceType       string    `json:"source_type"` // music, master, audiobook, podcast, youtube
	Path             string    `json:"path"`
	Title            string    `json:"title"`
	Artist           string    `json:"artist,omitempty"`
	Album            string    `json:"album,omitempty"`
	Codec            string    `json:"codec"`
	SampleRateHz     int       `json:"sample_rate_hz"`
	BitDepth         int       `json:"bit_depth"`
	Channels         int       `json:"channels"`
	DurationSec      float64   `json:"duration_sec"`
	FileSizeBytes    int64     `json:"file_size_bytes"`
	SonosCompatible  bool      `json:"sonos_compatible"`
	BookmarkSec      float64   `json:"bookmark_sec"`
	TranscriptStatus string    `json:"transcript_status"` // none, ttml, youtube, gemini
	Chapters         []Chapter `json:"chapters,omitempty"`
}

// HealthResponse is returned by GET /healthz on the loopback control server.
type HealthResponse struct {
	Status    string    `json:"status"`
	Version   string    `json:"version"`
	StartedAt time.Time `json:"started_at"`
	Zones     int       `json:"zones"`
}
