package store

import (
	"context"
	"math"
	"testing"
	"time"
)

func reading(at time.Time, rx, tx uint64, up int64) Reading {
	return Reading{At: at, Counters: Counters{RxBytes: rx, TxBytes: tx, UptimeSec: up}}
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

func TestRate(t *testing.T) {
	prev := reading(t0, 1_000_000, 500_000, 3600)
	cases := []struct {
		name   string
		cur    Reading
		gap    RateGap
		rx, tx float64 // bits per second
	}{
		// 7,500,000 bytes in 60 s = 1 Mbit/s; 750,000 bytes = 100 kbit/s.
		{"normal", reading(t0.Add(time.Minute), 8_500_000, 1_250_000, 3660), GapNone, 1_000_000, 100_000},
		{"idle", reading(t0.Add(time.Minute), 1_000_000, 500_000, 3660), GapNone, 0, 0},
		{"same time", reading(t0, 2_000_000, 600_000, 3600), GapClock, 0, 0},
		{"clock went back", reading(t0.Add(-time.Minute), 2_000_000, 600_000, 3660), GapClock, 0, 0},
		{"too long apart", reading(t0.Add(16*time.Minute), 2_000_000, 600_000, 4560), GapTooOld, 0, 0},
		{"reboot (uptime down)", reading(t0.Add(time.Minute), 9_000, 4_000, 30), GapRebooted, 0, 0},
		{"faster than the link", reading(t0.Add(time.Second), 1_000_000+400_000_000, 500_000, 3601), GapImplausible, 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, gap := Rate(prev, tc.cur)
			if gap != tc.gap {
				t.Fatalf("gap = %q, want %q", gap, tc.gap)
			}
			if gap != GapNone {
				if got != (Throughput{}) {
					t.Fatalf("a gap must carry no numbers: %+v", got)
				}
				return
			}
			if !near(got.RxBps, tc.rx) || !near(got.TxBps, tc.tx) || got.Window != time.Minute || !got.At.Equal(tc.cur.At) {
				t.Fatalf("got %+v, want rx %v tx %v", got, tc.rx, tc.tx)
			}
		})
	}
}

func TestRateCounterWrap32(t *testing.T) {
	// Tx wraps: 1,000 bytes before 2^32, then 6,500 after. 7,500 bytes in 60 s.
	prev := reading(t0, 10_000, wrap32-1_000, 100)
	got, gap := Rate(prev, reading(t0.Add(time.Minute), 10_000, 6_500, 160))
	if gap != GapNone || !near(got.TxBps, 1_000) || got.RxBps != 0 {
		t.Fatalf("wrap: %+v %q", got, gap)
	}
	// A 64-bit counter going down cannot be a wrap.
	big := reading(t0, wrap32+5_000, 0, 100)
	if _, gap := Rate(big, reading(t0.Add(time.Minute), 1_000, 0, 160)); gap != GapAnomaly {
		t.Fatalf("64-bit decrease: gap = %q", gap)
	}
}

func TestSummarize(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	f := func(v float64) *float64 { return &v }
	u := func(v uint64) *uint64 { return &v }
	i := func(v int64) *int64 { return &v }
	ok := func(at time.Time, rx, tx uint64, up int64, rxp, soc float64) Sample {
		return Sample{At: at, OK: true, RxPowerDBm: f(rxp), SoCTempC: f(soc), OpticTempC: f(soc - 20), PONRxBytes: u(rx), PONTxBytes: u(tx), UptimeSec: i(up)}
	}
	samples := []Sample{
		ok(t0, 0, 0, 1000, -16, 70),
		ok(t0.Add(1*time.Minute), 7_500_000, 750_000, 1060, -15.5, 72), // 1 Mbit/s, 100 kbit/s
		ok(t0.Add(2*time.Minute), 30_000_000, 750_000, 1120, -17, 74),  // 3 Mbit/s, 0
		{At: t0.Add(3 * time.Minute), ErrorKind: KindTimeout},          // failed poll
		ok(t0.Add(4*time.Minute), 100, 50, 10, -16.2, 71),              // rebooted: no rate
		ok(t0.Add(5*time.Minute), 7_500_100, 75_050, 70, -16.1, 71),    // 1 Mbit/s, 10 kbit/s
	}
	samples[2].ErrorKind = KindPartial
	for _, x := range samples {
		if err := s.InsertSample(ctx, x); err != nil {
			t.Fatal(err)
		}
	}
	sum, err := s.Summarize(ctx, t0, t0.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if sum.Samples != 6 || sum.Failed != 1 || sum.Partial != 1 {
		t.Fatalf("counts: %+v", sum)
	}
	if *sum.RxPowerMin != -17 || *sum.RxPowerMax != -15.5 || *sum.SoCMin != 70 || *sum.SoCMax != 74 || *sum.OpticMax != 54 {
		t.Fatalf("ranges: %+v", sum)
	}
	// Valid pairs: 0-1, 1-2, 4-5 (2-4 crosses the reboot). 3 minutes in all.
	if sum.Pairs != 3 || !near(sum.RxPeakBps, 3_000_000) || !near(sum.TxPeakBps, 100_000) {
		t.Fatalf("speed: %+v", sum)
	}
	if !near(sum.RxAvgBps, (1e6+3e6+1e6)/3) || !near(sum.TxAvgBps, (100_000+0+10_000)/3.0) {
		t.Fatalf("averages: rx %v tx %v", sum.RxAvgBps, sum.TxAvgBps)
	}

	empty, err := s.Summarize(ctx, t0.Add(-48*time.Hour), t0.Add(-24*time.Hour))
	if err != nil || empty.Samples != 0 || empty.Pairs != 0 || empty.RxPowerMin != nil {
		t.Fatalf("empty range: %+v %v", empty, err)
	}
	if err := s.Ping(ctx); err != nil {
		t.Fatal(err)
	}
}

// The ONT rebooted while the collector was stopped for longer than the old
// uptime: uptime is higher again, but the boot time moved forward, so the
// lower counters are a restart, not a 32-bit wrap (which would read as
// about 41 Mbit/s of traffic that never happened).
func TestRateRebootWhileCollectorStopped(t *testing.T) {
	prev := reading(t0, 1_000_000, 500_000, 60)
	if got, gap := Rate(prev, reading(t0.Add(14*time.Minute), 9_000, 4_000, 120)); gap != GapRebooted {
		t.Fatalf("got %+v, gap %q", got, gap)
	}
}
