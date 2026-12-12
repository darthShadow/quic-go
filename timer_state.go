package quic

import "github.com/quic-go/quic-go/internal/monotime"

// timerState tracks the deadline a time.Timer is armed for, so that the run loop does not
// reset a timer to the deadline it already has. A reset costs the runtime a timer-heap update.
// The zero value is a timer that needs arming.
type timerState struct {
	deadline monotime.Time
	armed    bool
}

// needsReset reports whether the timer must be reset to fire at deadline.
func (s *timerState) needsReset(deadline monotime.Time) bool {
	if s.armed && s.deadline == deadline {
		return false
	}
	s.deadline = deadline
	s.armed = true
	return true
}

// fired records that the timer's channel was received from. A timer that has fired stays
// quiet until it is reset, even to the deadline it fired for.
func (s *timerState) fired() { s.armed = false }
