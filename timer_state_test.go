package quic

import (
	"testing"
	"time"

	"github.com/quic-go/quic-go/internal/monotime"

	"github.com/stretchr/testify/require"
)

func TestTimerStateNeedsReset(t *testing.T) {
	now := monotime.Now()
	var s timerState

	// the first deadline arms the timer
	require.True(t, s.needsReset(now.Add(time.Second)))
	// the same deadline needs no reset, however often it is asked for
	require.False(t, s.needsReset(now.Add(time.Second)))
	require.False(t, s.needsReset(now.Add(time.Second)))
	// a different deadline, earlier or later, does
	require.True(t, s.needsReset(now.Add(time.Millisecond)))
	require.False(t, s.needsReset(now.Add(time.Millisecond)))
	require.True(t, s.needsReset(now.Add(time.Minute)))

	// a timer that fired is reset even to the deadline it fired for
	s.fired()
	require.True(t, s.needsReset(now.Add(time.Minute)))
	require.False(t, s.needsReset(now.Add(time.Minute)))

	// the zero deadline (nothing scheduled) is a deadline like any other
	var z timerState
	require.True(t, z.needsReset(0))
	require.False(t, z.needsReset(0))
}
