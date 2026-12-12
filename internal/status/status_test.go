package status

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/khorihutama/rumahnet/internal/ont"
)

var t0 = time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)

func TestHealthLifecycle(t *testing.T) {
	s := NewStore(time.Minute)
	now := t0
	s.now = func() time.Time { return now }

	if st := s.Current(); st.Health != "starting" || !st.Stale {
		t.Fatalf("starting: %+v", st)
	}

	s.Record(now, &ont.Snapshot{CollectedAt: now, Device: &ont.Device{Model: "HG8245W5-6T"}}, nil)
	if st := s.Current(); st.Health != "ok" || st.Stale || st.Snapshot == nil {
		t.Fatalf("ok: %+v", st)
	}

	now = t0.Add(time.Minute)
	s.Record(now, nil, errors.New("ont: connect 192.168.100.1:23: i/o timeout"))
	st := s.Current()
	if st.Health != "ont_unreachable" || st.LastErrorKind != "unreachable" || st.Snapshot == nil || st.Failures != 1 || st.Polls != 2 {
		t.Fatalf("failure keeps the last snapshot: %+v", st)
	}

	now = t0.Add(2 * time.Minute)
	s.Record(now, &ont.Snapshot{CollectedAt: now}, nil)
	now = t0.Add(10 * time.Minute) // no polls for 8 minutes
	if st := s.Current(); st.Health != "stale" || !st.Stale {
		t.Fatalf("stale: %+v", st)
	}
}

func TestAuthFailedHealth(t *testing.T) {
	s := NewStore(time.Minute)
	s.now = func() time.Time { return t0 }
	pause := t0.Add(5 * time.Minute)
	s.Record(t0, nil, fmt.Errorf("x: %w", ont.ErrAuth))
	s.SetLoginPausedUntil(pause)
	st := s.Current()
	if st.Health != "auth_failed" || !st.AuthFailed || !st.LoginPausedUntil.Equal(pause) {
		t.Fatalf("state = %+v", st)
	}
	s.Record(t0, &ont.Snapshot{CollectedAt: t0}, nil)
	s.SetLoginPausedUntil(time.Time{})
	if st := s.Current(); st.AuthFailed || st.Health != "ok" || !st.LoginPausedUntil.IsZero() {
		t.Fatalf("after recovery = %+v", st)
	}
}

func TestErrorKindHidesErrorText(t *testing.T) {
	s := NewStore(time.Minute)
	s.now = func() time.Time { return t0 }
	for err, kind := range map[error]string{
		fmt.Errorf("x: %w", ont.ErrAuth):                          ErrKindAuth,
		fmt.Errorf("poll: %w", context.DeadlineExceeded):          ErrKindTimeout,
		errors.New("ont: dial tcp 192.0.2.1:23: connect refused"): ErrKindUnreachable,
	} {
		s.Record(t0, nil, err)
		st := s.Current()
		b, _ := json.Marshal(st)
		if st.LastErrorKind != kind || strings.Contains(string(b), "192.0.2.1") || strings.Contains(string(b), "refused") {
			t.Fatalf("%v: %s", err, b)
		}
	}
	s.Record(t0, nil, nil)
	if st := s.Current(); st.LastErrorKind != ErrKindNoData {
		t.Fatalf("nil snapshot: %+v", st)
	}
}

func TestThroughputJSON(t *testing.T) {
	s := NewStore(time.Minute)
	b, _ := json.Marshal(s.Current())
	if strings.Contains(string(b), "throughput_rx_bps") || !strings.Contains(string(b), `"throughput_unavailable":"first_sample"`) {
		t.Fatalf("before any rate: %s", b)
	}
	s.SetThroughput(&Throughput{RxBps: 1e6, TxBps: 2e5, WindowSec: 60, At: t0}, "")
	b, _ = json.Marshal(s.Current())
	for _, want := range []string{`"throughput_rx_bps":1000000`, `"throughput_tx_bps":200000`, `"throughput_window_sec":60`, `"throughput_at":"2026-12-11T09:00:00Z"`} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("lacks %s: %s", want, b)
		}
	}
	if strings.Contains(string(b), "throughput_unavailable") {
		t.Fatalf("gap must clear: %s", b)
	}
	s.SetThroughput(nil, "rebooted")
	b, _ = json.Marshal(s.Current())
	if strings.Contains(string(b), "throughput_rx_bps") || !strings.Contains(string(b), `"throughput_unavailable":"rebooted"`) {
		t.Fatalf("after reboot: %s", b)
	}
}
