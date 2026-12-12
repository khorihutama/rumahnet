// Package status keeps the latest poll result and computes the health that
// the dashboard, /healthz and the Telegram bot report.
package status

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/khorihutama/rumahnet/internal/ont"
)

// Error kinds reported instead of the error text, which can carry the ONT
// address, host names or system details. The full error goes to the log.
const (
	ErrKindAuth        = "auth"        // the ONT rejected the login
	ErrKindTimeout     = "timeout"     // the poll ran out of time
	ErrKindUnreachable = "unreachable" // connect or I/O failure
	ErrKindNoData      = "no_data"     // the poll returned nothing
)

// State is the JSON body of /api/status.
type State struct {
	Health        string    `json:"health"`
	Stale         bool      `json:"stale"`
	LastPollAt    time.Time `json:"last_poll_at,omitzero"`
	LastOKAt      time.Time `json:"last_ok_at,omitzero"`
	LastErrorKind string    `json:"last_error_kind,omitempty"`
	Polls         uint64    `json:"polls"`
	Failures      uint64    `json:"failures"`
	AuthFailed    bool      `json:"auth_failed"`
	// LoginPausedUntil is set while login attempts are backed off after the
	// ONT rejected the credentials.
	LoginPausedUntil time.Time `json:"login_paused_until,omitzero"`
	// Throughput is the average PON speed between the last two good polls;
	// nil (fields absent) when it cannot be computed, with the reason in
	// ThroughputGap.
	*Throughput
	ThroughputGap string        `json:"throughput_unavailable,omitempty"`
	Snapshot      *ont.Snapshot `json:"snapshot,omitempty"` // last successful poll
}

// Throughput is an average speed in bits per second over WindowSec seconds.
type Throughput struct {
	RxBps     float64   `json:"throughput_rx_bps"`
	TxBps     float64   `json:"throughput_tx_bps"`
	WindowSec float64   `json:"throughput_window_sec"`
	At        time.Time `json:"throughput_at"`
}

// Store is safe for concurrent use.
type Store struct {
	interval time.Duration
	now      func() time.Time

	mu sync.RWMutex
	st State
}

// NewStore marks data stale after three missed poll intervals.
func NewStore(pollInterval time.Duration) *Store {
	return &Store{interval: pollInterval, now: time.Now, st: State{ThroughputGap: "first_sample"}}
}

// SetClock replaces the clock used to judge staleness (time.Now by default).
func (s *Store) SetClock(now func() time.Time) {
	s.mu.Lock()
	s.now = now
	s.mu.Unlock()
}

// ErrorKind classifies a poll error for the API.
func ErrorKind(err error) string {
	switch {
	case err == nil:
		return ErrKindNoData
	case errors.Is(err, ont.ErrAuth):
		return ErrKindAuth
	case errors.Is(err, context.DeadlineExceeded):
		return ErrKindTimeout
	default:
		return ErrKindUnreachable
	}
}

// Record stores one poll result. A failed poll keeps the previous snapshot,
// which then reports stale once it ages out.
func (s *Store) Record(at time.Time, snap *ont.Snapshot, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.st.Polls++
	s.st.LastPollAt = at
	s.st.AuthFailed = errors.Is(err, ont.ErrAuth)
	if err != nil || snap == nil {
		s.st.Failures++
		s.st.LastErrorKind = ErrorKind(err)
		return
	}
	s.st.LastOKAt = at
	s.st.LastErrorKind = ""
	s.st.Snapshot = snap
}

// SetThroughput stores the latest speed, or clears it with the reason why
// it is not available.
func (s *Store) SetThroughput(t *Throughput, gap string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.st.Throughput, s.st.ThroughputGap = t, gap
	if t != nil {
		s.st.ThroughputGap = ""
	}
}

// SetLoginPausedUntil records the login backoff deadline (zero clears it).
func (s *Store) SetLoginPausedUntil(t time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.st.LoginPausedUntil = t
}

// Current returns the state with health computed for now.
func (s *Store) Current() State {
	s.mu.RLock()
	st, now := s.st, s.now()
	s.mu.RUnlock()
	st.Stale = st.LastOKAt.IsZero() || now.Sub(st.LastOKAt) > 3*s.interval
	switch {
	case st.Polls == 0:
		st.Health = "starting"
	case st.AuthFailed:
		st.Health = "auth_failed"
	case st.LastErrorKind != "":
		st.Health = "ont_unreachable"
	case st.Stale:
		st.Health = "stale"
	default:
		st.Health = "ok"
	}
	return st
}
