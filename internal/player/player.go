package player

import (
	"context"
	"time"

	"github.com/wjkoh/ghostaudio/internal/api"
)

// ZonePlayer abstracts local macOS CoreAudio output and remote Sonos S2 rooms
// behind a single transport interface.
type ZonePlayer interface {
	ID() string
	Name() string
	Kind() string
	Play(ctx context.Context, uri string, title string, startSec float64) error
	Pause(ctx context.Context) error
	Resume(ctx context.Context) error
	Stop(ctx context.Context) error
	Seek(ctx context.Context, sec float64) error
	SetVolume(ctx context.Context, volume int) error
	SetRate(ctx context.Context, rate float64) error
	SetSleepTimer(ctx context.Context, duration time.Duration) error
	Status(ctx context.Context) (api.ZoneStatus, error)
}

// LANStreamer is an optional interface implemented by networked ZonePlayers
// (such as Sonos S2 rooms) that pull audio from GhostAudio's tokenized LAN
// HTTP media server instead of reading local filesystem paths directly.
type LANStreamer interface {
	SpeakerHost() string
	SetActiveMedia(mediaID, title, artist, streamURL string)
}

// Groupable is an optional interface implemented by hardware-syncable multi-room
// ZonePlayers (such as Sonos S2 rooms) supporting coordinator grouping and ungrouping.
type Groupable interface {
	UUID() string
	CoordinatorUUID() string
	BaseURL() string
	JoinCoordinator(ctx context.Context, coordinatorUUID, coordinatorBaseURL string) error
	LeaveGroup(ctx context.Context) error
}
