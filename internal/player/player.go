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
