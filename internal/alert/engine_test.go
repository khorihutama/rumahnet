package alert

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/khorihutama/rumahnet/internal/ont"
	"github.com/khorihutama/rumahnet/internal/telegram"
)

var t0 = time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC)

func f(v float64) *float64 { return &v }

// healthy mirrors the 2026-12-11 baseline.
func healthy() *ont.Snapshot {
	return &ont.Snapshot{
		Device: &ont.Device{Model: "HG8245W5-6T", UptimeSeconds: 8*86400 + 3*3600},
		Optic:  &ont.Optic{LinkStatus: "ok", RxPowerDBm: f(-16.04), TemperatureC: f(48)},
		Temps:  &ont.Temperatures{OpticC: f(48), SoCC: f(72)},
		WAN:    &ont.WAN{Interface: "INTERNET", IPv4: "10.0.2.111", IPv4Class: ont.ClassRFC1918, BehindCGNAT: true},
	}
}

type step struct {
	at   time.Duration
	snap *ont.Snapshot
	err  error
}

func run(t *testing.T, e *Engine, steps ...step) [][]Alert {
	t.Helper()
	var out [][]Alert
	for _, s := range steps {
		out = append(out, e.Observe(t0.Add(s.at), s.snap, s.err))
	}
	return out
}

func keys(as []Alert) []string {
	var k []string
	for _, a := range as {
		k = append(k, a.Key+":"+string(a.Level))
	}
	return k
}

func expect(t *testing.T, got []Alert, want ...string) {
	t.Helper()
	g := keys(got)
	if strings.Join(g, ",") != strings.Join(want, ",") {
		t.Fatalf("alerts = %v, want %v", g, want)
	}
}

func TestBaselineIsQuiet(t *testing.T) {
	e := NewEngine(DefaultConfig())
	res := run(t, e, step{0, healthy(), nil}, step{time.Minute, healthy(), nil})
	expect(t, res[0])
	expect(t, res[1])
}

func TestUnreachableNeedsConsecutiveFailuresThenRecovers(t *testing.T) {
	e := NewEngine(DefaultConfig()) // FailAfter 2
	down := errors.New("ont: connect 192.168.100.1:23: i/o timeout")
	res := run(t, e,
		step{0, healthy(), nil},
		step{1 * time.Minute, nil, down},
		step{2 * time.Minute, nil, down},
		step{3 * time.Minute, nil, down},
		step{4 * time.Minute, healthy(), nil},
	)
	expect(t, res[1])
	expect(t, res[2], KeyUnreachable+":problem")
	h := res[2][0].HTML()
	for _, want := range []string{"🔴 <b>ONT Tidak Terjangkau</b>", "Poll gagal: <code>2× berturut-turut</code>", "Penyebab: <code>koneksi Telnet ke ONT gagal</code>"} {
		if !strings.Contains(h, want) {
			t.Errorf("lacks %q:\n%s", want, h)
		}
	}
	if strings.Contains(h, "192.168.100.1") || strings.Contains(h, "i/o timeout") {
		t.Fatalf("error text leaked:\n%s", h)
	}
	expect(t, res[3]) // deduplicated
	expect(t, res[4], KeyUnreachable+":resolved")
}

func TestLoginRejectedAlertsOnceAndIsNotUnreachable(t *testing.T) {
	cfg := DefaultConfig()
	cfg.FailAfter = 1
	e := NewEngine(cfg)
	authErr := fmt.Errorf("poll: %w", ont.ErrAuth)
	res := run(t, e,
		step{0, healthy(), nil},
		step{1 * time.Minute, nil, authErr},
		step{6 * time.Minute, nil, authErr},
		step{16 * time.Minute, nil, authErr},
		step{36 * time.Minute, healthy(), nil},
	)
	expect(t, res[1], KeyAuthFailed+":problem")
	if h := res[1][0].HTML(); !strings.Contains(h, "ONT_PASSWORD") || !strings.HasPrefix(h, "🔴 <b>Login Telnet ONT Ditolak</b>") {
		t.Fatalf("html = %q", h)
	}
	expect(t, res[2]) // deduplicated, and never "unreachable"
	expect(t, res[3])
	expect(t, res[4], KeyAuthFailed+":resolved")
}

func TestSingleFailureDoesNotAlertOrRecover(t *testing.T) {
	e := NewEngine(DefaultConfig())
	res := run(t, e, step{0, healthy(), nil}, step{time.Minute, nil, errors.New("x")}, step{2 * time.Minute, healthy(), nil})
	expect(t, res[1])
	expect(t, res[2])
}

func TestUnreachableReminder(t *testing.T) {
	cfg := DefaultConfig()
	cfg.FailAfter = 1
	e := NewEngine(cfg)
	down := errors.New("refused")
	res := run(t, e,
		step{0, nil, down},
		step{5 * time.Hour, nil, down},
		step{6 * time.Hour, nil, down},
		step{7 * time.Hour, nil, down},
	)
	expect(t, res[0], KeyUnreachable+":problem")
	expect(t, res[1])
	expect(t, res[2], KeyUnreachable+":reminder")
	if h := res[2][0].HTML(); !strings.HasPrefix(h, "🔴 <b>Masih Terjadi: ONT Tidak Terjangkau</b>") {
		t.Fatalf("reminder = %q", h)
	}
	expect(t, res[3])
}

func TestRebootDetectedWhenUptimeDrops(t *testing.T) {
	e := NewEngine(DefaultConfig())
	rebooted := healthy()
	rebooted.Device.UptimeSeconds = 95
	later := healthy()
	later.Device.UptimeSeconds = 155
	res := run(t, e, step{0, healthy(), nil}, step{time.Minute, rebooted, nil}, step{2 * time.Minute, later, nil})
	expect(t, res[1], KeyReboot+":event")
	if h := res[1][0].HTML(); !strings.Contains(h, "Uptime sebelumnya: <code>8 hari 03:00:00</code>") || !strings.Contains(h, "Uptime sekarang: <code>0 hari 00:01:35</code>") {
		t.Fatalf("html = %q", h)
	}
	expect(t, res[2])
}

func TestRebootAfterOutageAlertsBoth(t *testing.T) {
	cfg := DefaultConfig()
	cfg.FailAfter = 1
	e := NewEngine(cfg)
	rebooted := healthy()
	rebooted.Device.UptimeSeconds = 120
	res := run(t, e, step{0, healthy(), nil}, step{time.Minute, nil, errors.New("down")}, step{3 * time.Minute, rebooted, nil})
	expect(t, res[2], KeyUnreachable+":resolved", KeyReboot+":event")
}

func TestWANIPv4Change(t *testing.T) {
	e := NewEngine(DefaultConfig())
	cgnat2 := healthy()
	cgnat2.WAN.IPv4, cgnat2.WAN.IPv4Class = "10.0.4.55", ont.ClassRFC1918
	public := healthy()
	public.WAN.IPv4, public.WAN.IPv4Class = "203.0.113.56", ont.ClassPublic
	cgnat6598 := healthy()
	cgnat6598.WAN.IPv4, cgnat6598.WAN.IPv4Class = "100.64.3.4", ont.ClassRFC6598
	none := healthy()
	none.WAN.IPv4, none.WAN.IPv4Class = "", ont.ClassNone

	res := run(t, e,
		step{0, healthy(), nil},
		step{1 * time.Hour, cgnat2, nil},
		step{2 * time.Hour, public, nil},
		step{3 * time.Hour, public, nil},
		step{4 * time.Hour, cgnat6598, nil},
		step{5 * time.Hour, none, nil},
		step{6 * time.Hour, cgnat2, nil},
	)
	expect(t, res[1], KeyWANIPv4+":event")
	if h := res[1][0].HTML(); !strings.Contains(h, "Sebelumnya: <code>10.0.2.111 (CGNAT · RFC 1918)</code>") ||
		!strings.Contains(h, "Sekarang: <code>10.0.4.55 (CGNAT · RFC 1918)</code>") ||
		strings.Contains(h, "tidak dikirim ke Telegram") {
		t.Fatalf("html = %q", h)
	}
	expect(t, res[2], KeyWANIPv4+":event")
	if h := res[2][0].HTML(); !strings.Contains(h, "Sebelumnya: <code>10.0.4.55 (CGNAT · RFC 1918)</code>") ||
		!strings.Contains(h, "Sekarang: <code>203.0.113.56 (IP publik)</code>") || !strings.Contains(h, "IP publik: bisa dijangkau") {
		t.Fatalf("html = %q", h)
	}
	expect(t, res[3])
	expect(t, res[4], KeyWANIPv4+":event")
	if h := res[4][0].HTML(); !strings.Contains(h, "Sebelumnya: <code>203.0.113.56 (IP publik)</code>") ||
		!strings.Contains(h, "Sekarang: <code>100.64.3.4 (CGNAT · RFC 6598)</code>") {
		t.Fatalf("html = %q", h)
	}
	expect(t, res[5], KeyWANIPv4+":event")
	if h := res[5][0].HTML(); !strings.Contains(h, "Sebelumnya: <code>100.64.3.4 (CGNAT · RFC 6598)</code>") ||
		!strings.Contains(h, "Sekarang: <code>tidak ada</code>") || strings.Contains(h, "()") {
		t.Fatalf("html = %q", h)
	}
	expect(t, res[6], KeyWANIPv4+":event")
	if h := res[6][0].HTML(); !strings.Contains(h, "Sebelumnya: <code>tidak ada</code>") ||
		!strings.Contains(h, "Sekarang: <code>10.0.4.55 (CGNAT · RFC 1918)</code>") || strings.Contains(h, "()") {
		t.Fatalf("html = %q", h)
	}
}

func TestFormatWANIPv4Fallbacks(t *testing.T) {
	for _, tc := range []struct {
		addr  string
		class ont.AddressClass
		want  string
	}{
		{"10.0.2.111", ont.ClassRFC1918, "10.0.2.111 (CGNAT · RFC 1918)"},
		{"100.64.3.4", ont.ClassRFC6598, "100.64.3.4 (CGNAT · RFC 6598)"},
		{"203.0.113.56", ont.ClassPublic, "203.0.113.56 (IP publik)"},
		{"169.254.1.1", ont.ClassOther, "169.254.1.1 (alamat khusus)"},
		{"", ont.ClassNone, "tidak ada"},
		{"", "", "tidak ada"},
		{"", ont.ClassRFC1918, "CGNAT · RFC 1918"},
		{"10.0.2.111", "", "10.0.2.111"},
		{"10.0.2.111", ont.ClassNone, "10.0.2.111"},
	} {
		if got := formatWANIPv4(tc.addr, tc.class); got != tc.want {
			t.Errorf("formatWANIPv4(%q, %q) = %q, want %q", tc.addr, tc.class, got, tc.want)
		}
	}
}

func TestWANIPv4ChangeCooldown(t *testing.T) {
	e := NewEngine(DefaultConfig()) // 30m cooldown
	a, b := healthy(), healthy()
	b.WAN.IPv4 = "10.1.2.3"
	res := run(t, e,
		step{0, a, nil},
		step{1 * time.Minute, b, nil},
		step{2 * time.Minute, a, nil},  // flapping back within cooldown
		step{40 * time.Minute, b, nil}, // past cooldown
	)
	expect(t, res[1], KeyWANIPv4+":event")
	expect(t, res[2])
	expect(t, res[3], KeyWANIPv4+":event")
}

func TestRxPowerThresholds(t *testing.T) {
	e := NewEngine(DefaultConfig())
	weak, strong, back := healthy(), healthy(), healthy()
	weak.Optic.RxPowerDBm = f(-26.5)
	strong.Optic.RxPowerDBm = f(-7.5)
	res := run(t, e,
		step{0, healthy(), nil},
		step{1 * time.Hour, weak, nil},
		step{2 * time.Hour, weak, nil},
		step{3 * time.Hour, back, nil},
		step{4 * time.Hour, strong, nil},
	)
	expect(t, res[1], KeyRxLow+":problem")
	if h := res[1][0].HTML(); !strings.HasPrefix(h, "🟡 <b>Peringatan Redaman Optik</b>") ||
		!strings.Contains(h, "RxPower: <code>-26,50 dBm</code>") || !strings.Contains(h, "Batas bawah: <code>-25,00 dBm</code>") {
		t.Fatalf("html = %q", h)
	}
	if h := res[3][0].HTML(); !strings.HasPrefix(h, "🟢 <b>Sinyal Optik Kembali Normal</b>") {
		t.Fatalf("resolved = %q", h)
	}
	expect(t, res[2])
	expect(t, res[3], KeyRxLow+":resolved")
	expect(t, res[4], KeyRxHigh+":problem")
}

func TestRxPowerBoundaryIsInRange(t *testing.T) {
	e := NewEngine(DefaultConfig())
	edge := healthy()
	edge.Optic.RxPowerDBm = f(-25)
	expect(t, e.Observe(t0, edge, nil))
}

func TestOpticLinkDown(t *testing.T) {
	e := NewEngine(DefaultConfig())
	down := healthy()
	down.Optic = &ont.Optic{LinkStatus: "no signal"} // RxPower "--"
	res := run(t, e, step{0, healthy(), nil}, step{time.Minute, down, nil}, step{2 * time.Minute, healthy(), nil})
	expect(t, res[1], KeyOpticLink+":problem")
	expect(t, res[2], KeyOpticLink+":resolved")
}

func TestTemperatureThresholds(t *testing.T) {
	e := NewEngine(DefaultConfig())
	hot := healthy()
	hot.Temps.SoCC = f(82) // >= threshold
	hot.Temps.OpticC = f(61)
	res := run(t, e, step{0, healthy(), nil}, step{time.Minute, hot, nil}, step{time.Hour, healthy(), nil})
	expect(t, res[1], KeySoCTemp+":problem", KeyOpticTemp+":problem")
	expect(t, res[2], KeySoCTemp+":resolved", KeyOpticTemp+":resolved")
}

func TestOpticTempFallsBackToTransceiver(t *testing.T) {
	e := NewEngine(DefaultConfig())
	s := healthy()
	s.Temps = nil
	s.Optic.TemperatureC = f(65)
	expect(t, e.Observe(t0, s, nil), KeyOpticTemp+":problem")
}

func TestFlappingThresholdIsSuppressedByCooldown(t *testing.T) {
	e := NewEngine(DefaultConfig()) // 30m cooldown
	hot := healthy()
	hot.Temps.SoCC = f(83)
	res := run(t, e,
		step{0, hot, nil},                     // problem
		step{1 * time.Minute, healthy(), nil}, // resolved
		step{2 * time.Minute, hot, nil},       // within cooldown: silent
		step{3 * time.Minute, healthy(), nil}, // silent, never announced
		step{4 * time.Minute, hot, nil},       // silent
		step{31 * time.Minute, hot, nil},      // cooldown over: announced
	)
	expect(t, res[0], KeySoCTemp+":problem")
	expect(t, res[1], KeySoCTemp+":resolved")
	expect(t, res[2])
	expect(t, res[3])
	expect(t, res[4])
	expect(t, res[5], KeySoCTemp+":problem")
}

func TestMissingSectionsKeepState(t *testing.T) {
	e := NewEngine(DefaultConfig())
	weak := healthy()
	weak.Optic.RxPowerDBm = f(-27)
	partial := &ont.Snapshot{Errors: []string{"optic failed"}}
	res := run(t, e, step{0, weak, nil}, step{time.Minute, partial, nil})
	expect(t, res[0], KeyRxLow+":problem")
	expect(t, res[1]) // no data is not a recovery
}

func TestAlertHTML(t *testing.T) {
	wib := time.FixedZone("WIB", 7*3600)
	a := Alert{Key: KeyRxLow, Level: LevelProblem, Title: "Peringatan Redaman Optik",
		Facts: []Fact{{"RxPower", "-26,50 dBm"}, {"Batas bawah", "-25,00 dBm"}},
		Note:  "Periksa konektor & kabel <fiber>.", At: t0.In(wib)}
	want := "🟡 <b>Peringatan Redaman Optik</b>\n" +
		"\n" +
		"RxPower: <code>-26,50 dBm</code>\n" +
		"Batas bawah: <code>-25,00 dBm</code>\n" +
		"\n" +
		"Periksa konektor &amp; kabel &lt;fiber&gt;.\n" +
		"\n" +
		"<i>RumahNet · 11 Des 2026 15:00:00 WIB</i>"
	if got := a.HTML(); got != want {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	test := Alert{Key: KeyTest, Level: LevelEvent, Title: "Uji Notifikasi RumahNet", At: t0}
	if got := test.HTML(); got != "🧪 <b>Uji Notifikasi RumahNet</b>\n\n<i>RumahNet · 11 Des 2026 08:00:00 UTC</i>" {
		t.Fatalf("test alert = %q", got)
	}
}

var (
	ipv4 = regexp.MustCompile(`\b\d{1,3}(\.\d{1,3}){3}\b`)
	ipv6 = regexp.MustCompile(`(?i)\b[0-9a-f]{1,4}(:[0-9a-f]{0,4}){3,7}\b|::`) // HH:MM:SS has two colons
	mac  = regexp.MustCompile(`(?i)\b[0-9a-f]{2}([:-][0-9a-f]{2}){5}\b`)
)

// TestEveryAlertIsSafeHTML drives every key through problem, reminder and
// recovery with hostile values and checks each message: valid Telegram
// HTML, badge and bold title first, timestamp last, short, and no ONT
// management address, IPv6, MAC, credential or raw error text. Only the
// WAN IPv4 change alert may carry WAN IPv4 addresses.
func TestEveryAlertIsSafeHTML(t *testing.T) {
	cfg := DefaultConfig()
	cfg.FailAfter, cfg.Cooldown, cfg.Remind = 1, time.Minute, time.Hour
	e := NewEngine(cfg)
	bad := healthy()
	bad.Device.UptimeSeconds = 60
	bad.WAN.IPv4, bad.WAN.IPv4Class = "203.0.113.56", ont.ClassPublic
	bad.Optic.LinkStatus = `<b>los</b> & "x"`
	bad.Optic.RxPowerDBm = f(-27.5)
	bad.Temps.SoCC, bad.Temps.OpticC = f(90), f(70)
	strong := healthy()
	strong.Optic.RxPowerDBm = f(-5)
	secretErr := fmt.Errorf("dial tcp 192.168.100.1:23 user=admin password=hunter2 mac 00:11:22:33:44:55: %w", errors.New("refused"))

	var all []Alert
	for _, s := range []step{
		{0, healthy(), nil},
		{time.Minute, bad, nil},
		{2 * time.Hour, bad, nil}, // reminders
		{3 * time.Hour, healthy(), nil},
		{4 * time.Hour, strong, nil},
		{5 * time.Hour, healthy(), nil},
		{6 * time.Hour, nil, secretErr},
		{8 * time.Hour, nil, secretErr},
		{9 * time.Hour, healthy(), nil},
		{10 * time.Hour, nil, fmt.Errorf("poll: %w: password=hunter2", ont.ErrAuth)},
		{11 * time.Hour, healthy(), nil},
	} {
		all = append(all, e.Observe(t0.Add(s.at), s.snap, s.err)...)
	}
	all = append(all, Alert{Key: KeyTest, Level: LevelEvent, Title: "Uji Notifikasi RumahNet", Note: "Tidak ada tindakan.", At: t0})

	seen := map[string]bool{}
	for _, a := range all {
		seen[a.Key+":"+string(a.Level)] = true
		h := a.HTML()
		if err := telegram.CheckHTML(h); err != nil {
			t.Errorf("%s/%s: %v\n%s", a.Key, a.Level, err, h)
		}
		first, _, _ := strings.Cut(h, "\n")
		if !strings.HasPrefix(first, a.badge()+" <b>") || !strings.HasSuffix(first, "</b>") {
			t.Errorf("%s: first line %q", a.Key, first)
		}
		if !strings.HasSuffix(h, "</i>") || !strings.Contains(h, "<i>RumahNet · ") {
			t.Errorf("%s: no footer: %q", a.Key, h)
		}
		if n := utf8.RuneCountInString(h); n > 600 {
			t.Errorf("%s: %d characters", a.Key, n)
		}
		for _, leak := range []string{"hunter2", "admin", "refused", "192.168.100.1", "<b>los", `"x"`} {
			if strings.Contains(h, leak) {
				t.Errorf("%s leaks %q:\n%s", a.Key, leak, h)
			}
		}
		if ipv6.MatchString(h) || mac.MatchString(h) {
			t.Errorf("%s: ipv6/mac in %q", a.Key, h)
		}
		if a.Key != KeyWANIPv4 && ipv4.MatchString(h) {
			t.Errorf("%s: unexpected ipv4 in %q", a.Key, h)
		}
	}
	for _, k := range []string{
		KeyAuthFailed + ":problem", KeyAuthFailed + ":resolved",
		KeyUnreachable + ":problem", KeyUnreachable + ":reminder", KeyUnreachable + ":resolved",
		KeyOpticLink + ":problem", KeyOpticLink + ":reminder", KeyOpticLink + ":resolved",
		KeyRxLow + ":problem", KeyRxLow + ":resolved", KeyRxHigh + ":problem", KeyRxHigh + ":resolved",
		KeySoCTemp + ":problem", KeySoCTemp + ":resolved", KeyOpticTemp + ":problem", KeyOpticTemp + ":resolved",
		KeyReboot + ":event", KeyWANIPv4 + ":event", KeyTest + ":event",
	} {
		if !seen[k] {
			t.Errorf("not covered: %s", k)
		}
	}
	if s := mustFind(t, all, KeyOpticLink, LevelProblem).HTML(); !strings.Contains(s, "<code>&lt;b&gt;los&lt;/b&gt; &amp; &#34;x&#34;</code>") {
		t.Errorf("link status not escaped: %q", s)
	}
}

func mustFind(t *testing.T, as []Alert, key string, lv Level) Alert {
	t.Helper()
	for _, a := range as {
		if a.Key == key && a.Level == lv {
			return a
		}
	}
	t.Fatalf("no %s/%s", key, lv)
	return Alert{}
}
