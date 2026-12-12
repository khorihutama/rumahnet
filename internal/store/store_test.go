package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/khorihutama/rumahnet/internal/ont"
)

var wib = time.FixedZone("WIB", 7*3600)

// t0 is 10:00 WIB on 30 November 2026.
var t0 = time.Date(2026, 11, 30, 10, 0, 0, 0, wib)

func open(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(context.Background(), Options{Path: path, Retention: 30 * 24 * time.Hour, Location: wib})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func newStore(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "data", "rumahnet.db")
	s := open(t, path)
	t.Cleanup(func() { s.Close() })
	return s, path
}

// sim feeds counter readings one poll minute apart, like the daemon.
type sim struct {
	t   *testing.T
	s   *Store
	at  time.Time
	up  int64
	rx  uint64
	tx  uint64
	got []TrafficUpdate
}

func (m *sim) poll(drx, dtx uint64) TrafficUpdate {
	m.t.Helper()
	m.rx += drx
	m.tx += dtx
	return m.read()
}

func (m *sim) read() TrafficUpdate {
	m.t.Helper()
	u, err := m.s.AddTraffic(context.Background(), m.at, Counters{RxBytes: m.rx, TxBytes: m.tx, UptimeSec: m.up})
	if err != nil {
		m.t.Fatal(err)
	}
	m.got = append(m.got, u)
	m.at = m.at.Add(time.Minute)
	m.up += 60
	return u
}

func month(t *testing.T, s *Store, key string) Month {
	t.Helper()
	ms, err := s.Months(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range ms {
		if m.Month == key {
			return m
		}
	}
	t.Fatalf("month %s not found in %+v", key, ms)
	return Month{}
}

func TestCounterDelta(t *testing.T) {
	for _, c := range []struct {
		name      string
		prev, cur uint64
		reboot    bool
		want      uint64
		step      Step
	}{
		{"normal", 1000, 1500, false, 500, StepNormal},
		{"unchanged", 1000, 1000, false, 0, StepNormal},
		{"reboot counts the new value", 4_000_000_000, 1234, true, 1234, StepReset},
		{"reboot even if higher", 10, 50, true, 50, StepReset},
		{"32-bit wrap", wrap32 - 100, 50, false, 150, StepWrap},
		{"wrap from just below 2^32", wrap32 - 1, 0, false, 1, StepWrap},
		{"64-bit went down: count new value only", wrap32 + 10, 5, false, 5, StepAnomaly},
	} {
		got, step := counterDelta(c.prev, c.cur, c.reboot)
		if got != c.want || step != c.step {
			t.Errorf("%s: got %d %s, want %d %s", c.name, got, step, c.want, c.step)
		}
	}
}

func TestTrafficNormalIncrement(t *testing.T) {
	s, _ := newStore(t)
	m := &sim{t: t, s: s, at: t0, up: 3600, rx: 3_000_000_000, tx: 1_000_000_000}
	if u := m.read(); u.Step != StepFirst || u.RxDelta != 0 || u.TxDelta != 0 {
		t.Fatalf("first reading must only set the baseline: %+v", u)
	}
	for range 10 {
		m.poll(1_000_000, 200_000)
	}
	got := month(t, s, "2026-11")
	if got.RxBytes != 10_000_000 || got.TxBytes != 2_000_000 || got.Resets != 0 || got.Wraps != 0 {
		t.Fatalf("got %+v", got)
	}
}

func TestTrafficONTReboot(t *testing.T) {
	s, _ := newStore(t)
	m := &sim{t: t, s: s, at: t0, up: 86400, rx: 3_612_840_962, tx: 4_191_465_358}
	m.read()
	m.poll(5_000, 1_000)
	// ONT reboots: uptime and counters restart.
	m.up, m.rx, m.tx = 30, 7_000, 2_000
	if u := m.read(); u.Step != StepReset || u.RxDelta != 7_000 || u.TxDelta != 2_000 {
		t.Fatalf("reboot: %+v", u)
	}
	m.poll(3_000, 500)
	got := month(t, s, "2026-11")
	if got.RxBytes != 5_000+7_000+3_000 || got.TxBytes != 1_000+2_000+500 || got.Resets != 1 || got.Wraps != 0 {
		t.Fatalf("got %+v", got)
	}
}

func TestTrafficRebootWhileCollectorStopped(t *testing.T) {
	s, _ := newStore(t)
	m := &sim{t: t, s: s, at: t0, up: 600, rx: 900_000, tx: 400_000}
	m.read()
	// The collector stops for 3 hours; the ONT reboots meanwhile, so its
	// uptime (2h) is higher than the last one seen (11m) but counters restarted.
	m.at = m.at.Add(3 * time.Hour)
	m.up, m.rx, m.tx = 7200, 50_000, 20_000
	if u := m.read(); u.Step != StepReset || u.RxDelta != 50_000 || u.TxDelta != 20_000 {
		t.Fatalf("must be a reset, not a fake 4 GiB wrap: %+v", u)
	}
}

func TestTrafficCounterWrap32(t *testing.T) {
	s, _ := newStore(t)
	// Tx is 103 MB below 2^32, as seen on the live ONT.
	m := &sim{t: t, s: s, at: t0, up: 86400, rx: 3_612_840_962, tx: 4_191_465_358}
	m.read()
	m.poll(1_000, 100_000_000)        // tx now 4_291_465_358
	m.tx = m.tx + 10_000_000 - wrap32 // wraps: +10 MB past 2^32
	if u := m.read(); u.Step != StepWrap || u.TxDelta != 10_000_000 || u.RxDelta != 0 {
		t.Fatalf("wrap: %+v", u)
	}
	m.poll(0, 5)
	got := month(t, s, "2026-11")
	if got.TxBytes != 110_000_005 || got.RxBytes != 1_000 || got.Wraps != 1 || got.Resets != 0 {
		t.Fatalf("got %+v", got)
	}
}

func TestTrafficCollectorRestart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rumahnet.db")
	s := open(t, path)
	m := &sim{t: t, s: s, at: t0, up: 1000, rx: 1_000_000, tx: 1_000_000}
	m.read()
	m.poll(400, 40)
	m.poll(600, 60)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// Restart: the ONT kept counting while the collector was down for 2h.
	s = open(t, path)
	defer s.Close()
	m.s = s
	m.at = m.at.Add(2 * time.Hour)
	m.up += 7200
	if u := m.poll(9_000, 900); u.Step != StepNormal || u.RxDelta != 9_000 || u.TxDelta != 900 {
		t.Fatalf("after restart: %+v", u)
	}
	got := month(t, s, "2026-11")
	if got.RxBytes != 10_000 || got.TxBytes != 1_000 {
		t.Fatalf("restart lost or doubled bytes: %+v", got)
	}
}

func TestTrafficMonthRolloverArchives(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rumahnet.db")
	s := open(t, path)
	// 23:58 WIB on 30 November (16:58 UTC, still November in UTC as well).
	start := time.Date(2026, 11, 30, 23, 58, 0, 0, wib)
	m := &sim{t: t, s: s, at: start, up: 5000, rx: 100, tx: 100}
	m.read()           // 23:58 baseline
	m.poll(1_000, 100) // 23:59 November
	m.poll(2_000, 200) // 00:00 1 December (WIB) -> new month
	m.poll(4_000, 400) // 00:01
	nov := month(t, s, "2026-11")
	dec := month(t, s, "2026-12")
	if nov.RxBytes != 1_000 || nov.TxBytes != 100 {
		t.Fatalf("November: %+v", nov)
	}
	if dec.RxBytes != 6_000 || dec.TxBytes != 600 {
		t.Fatalf("December: %+v", dec)
	}

	// Restart in the middle of December: November stays frozen.
	s.Close()
	s = open(t, path)
	defer s.Close()
	m.s = s
	m.poll(8_000, 800)
	if got := month(t, s, "2026-11"); got != nov {
		t.Fatalf("archived month changed: %+v -> %+v", nov, got)
	}
	if got := month(t, s, "2026-12"); got.RxBytes != 14_000 || got.TxBytes != 1_400 {
		t.Fatalf("December after restart: %+v", got)
	}
	ms, _ := s.Months(context.Background(), 10)
	if len(ms) != 2 || ms[0].Month != "2026-12" || ms[1].Month != "2026-11" {
		t.Fatalf("months newest first: %+v", ms)
	}
	var total uint64
	for _, u := range m.got {
		total += u.RxDelta
	}
	if total != ms[0].RxBytes+ms[1].RxBytes {
		t.Fatalf("sum of deltas %d != stored %d", total, ms[0].RxBytes+ms[1].RxBytes)
	}
}

func TestTrafficClockBackDoesNotReopenArchive(t *testing.T) {
	s, _ := newStore(t)
	m := &sim{t: t, s: s, at: time.Date(2026, 12, 1, 0, 5, 0, 0, wib), up: 100, rx: 10, tx: 10}
	m.read()
	m.at = time.Date(2026, 11, 30, 23, 0, 0, 0, wib) // host clock jumped back
	if u := m.poll(500, 50); u.Month != "2026-12" || u.RxDelta != 500 {
		t.Fatalf("clock back: %+v", u)
	}
	if ms, _ := s.Months(context.Background(), 10); len(ms) != 1 {
		t.Fatalf("no row for the older month expected: %+v", ms)
	}
}

func TestSampleRoundTripAndHistory(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	f := func(v float64) *float64 { return &v }
	base := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	for i := range 12 { // one sample every 5 minutes for an hour
		x := Sample{At: base.Add(time.Duration(i) * 5 * time.Minute), OK: true, RxPowerDBm: f(-16 - float64(i%2)), SoCTempC: f(60), OpticTempC: f(48)}
		if err := s.InsertSample(ctx, x); err != nil {
			t.Fatal(err)
		}
	}
	// A failed poll is stored but excluded from the averages.
	if err := s.InsertSample(ctx, Sample{At: base.Add(61 * time.Minute), ErrorKind: KindTimeout}); err != nil {
		t.Fatal(err)
	}
	pts, err := s.History(ctx, base, base.Add(2*time.Hour), 30*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(pts) != 2 {
		t.Fatalf("want 2 buckets, got %+v", pts)
	}
	if *pts[0].RxPowerDBm != -16.5 || *pts[0].SoCTempC != 60 || !pts[0].At.Equal(base) {
		t.Fatalf("bucket 0: %+v", pts[0])
	}
	if n, _ := s.CountSamples(ctx); n != 13 {
		t.Fatalf("samples: %d", n)
	}
}

func TestPruneKeepsRetentionWindow(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	for _, age := range []time.Duration{31 * 24 * time.Hour, 30*24*time.Hour + time.Minute, 29 * 24 * time.Hour, time.Hour} {
		if err := s.InsertSample(ctx, Sample{At: now.Add(-age), OK: true}); err != nil {
			t.Fatal(err)
		}
	}
	n, err := s.Prune(ctx, now)
	if err != nil || n != 2 {
		t.Fatalf("pruned %d, %v", n, err)
	}
	if left, _ := s.CountSamples(ctx); left != 2 {
		t.Fatalf("left %d", left)
	}
}

func TestSampleFromPollDropsAddresses(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	snap := &ont.Snapshot{
		DurationMS: 1400,
		Device:     &ont.Device{Model: "HG8245W5-6T", UptimeSeconds: 7200},
		Optic:      &ont.Optic{LinkStatus: "ok", RxPowerDBm: f(-16.04), TxPowerDBm: f(2.36), TemperatureC: f(48)},
		Temps:      &ont.Temperatures{OpticC: f(47), SoCC: f(61), WiFiC: []float64{44, 52}},
		WAN:        &ont.WAN{IPv4: "203.0.113.56", IPv4Class: ont.ClassPublic, HasIPv6Prefix: true},
		PON:        &ont.PONStats{RxOctets: 10, TxOctets: 20},
	}
	x := SampleFromPoll(t0, snap, nil)
	if !x.OK || x.ErrorKind != KindNone || *x.OpticTempC != 47 || *x.WiFiTempC != 52 || !*x.LinkOK ||
		*x.BehindCGNAT || x.IPv4Class != ont.ClassPublic || *x.UptimeSec != 7200 || *x.PollMS != 1400 {
		t.Fatalf("sample: %+v", x)
	}
	if c, ok := x.Counters(); !ok || c != (Counters{RxBytes: 10, TxBytes: 20, UptimeSec: 7200}) {
		t.Fatalf("counters: %+v %v", c, ok)
	}

	snap.Device = nil // no uptime: a wrap cannot be told from a reboot
	if _, ok := SampleFromPoll(t0, snap, nil).Counters(); ok {
		t.Fatal("reading without uptime must be skipped")
	}
	for err, kind := range map[error]ErrorKind{
		ont.ErrAuth:                    KindAuth,
		context.DeadlineExceeded:       KindTimeout,
		errors.New("connect: refused"): KindUnreachable,
	} {
		if x := SampleFromPoll(t0, nil, err); x.OK || x.ErrorKind != kind {
			t.Fatalf("%v: %+v", err, x)
		}
	}
}

func TestDatabaseFilePermissions(t *testing.T) {
	if !checkPerms {
		t.Skip("Unix permissions do not apply on Windows")
	}
	dir := filepath.Join(t.TempDir(), "data")
	path := filepath.Join(dir, "rumahnet.db")
	s := open(t, path)
	if err := s.InsertSample(context.Background(), Sample{At: t0, OK: true}); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]os.FileMode{dir: 0o700, path: 0o600, path + "-wal": 0o600, path + "-shm": 0o600} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s: %04o, want %04o", filepath.Base(p), got, want)
		}
	}
	s.Close()

	// A file loosened by hand is tightened again on the next start.
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	s = open(t, path)
	defer s.Close()
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Fatalf("reopened file mode %04o", info.Mode().Perm())
	}
}

func TestOpenRejectsBadPathAndNewerSchema(t *testing.T) {
	if _, err := Open(context.Background(), Options{Path: "x.db?mode=ro"}); err == nil {
		t.Fatal("path with ? must be refused")
	}
	path := filepath.Join(t.TempDir(), "r.db")
	s := open(t, path)
	if _, err := s.db.Exec("PRAGMA user_version = 99"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := Open(context.Background(), Options{Path: path}); err == nil {
		t.Fatal("newer schema must be refused")
	}
}
