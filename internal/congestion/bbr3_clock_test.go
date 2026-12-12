package congestion

import (
	"time"

	"github.com/quic-go/quic-go/internal/monotime"
)

// mockClock is a Clock that only moves when a test advances it.
type mockClock monotime.Time

func (c *mockClock) Now() monotime.Time {
	return monotime.Time(*c)
}

func (c *mockClock) Advance(d time.Duration) {
	*c = mockClock(monotime.Time(*c).Add(d))
}
