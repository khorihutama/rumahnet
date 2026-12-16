// Package alert turns ONT snapshots into deduplicated notifications.
//
// Conditions (unreachable, link down, RxPower and temperature out of range)
// alert once on entry, remind while they persist, and send a recovery when
// they clear. Events (reboot, WAN IPv4 change) alert once per occurrence.
// A cooldown suppresses flapping for both.
package alert

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/khorihutama/rumahnet/internal/ont"
	"github.com/khorihutama/rumahnet/internal/status"
	"github.com/khorihutama/rumahnet/internal/telegram"
)

// Level is the kind of notification.
type Level string

const (
	LevelProblem  Level = "problem"
	LevelReminder Level = "reminder"
	LevelResolved Level = "resolved"
	LevelEvent    Level = "event"
)

// Keys identify each condition or event for deduplication.
const (
	KeyAuthFailed  = "ont_login_rejected"
	KeyUnreachable = "ont_unreachable"
	KeyOpticLink   = "optic_link"
	KeyRxLow       = "rx_power_low"
	KeyRxHigh      = "rx_power_high"
	KeySoCTemp     = "soc_temperature"
	KeyOpticTemp   = "optic_temperature"
	KeyReboot      = "ont_reboot"
	KeyWANIPv4     = "wan_ipv4_change"
	KeyTest        = "test" // --test-alert
)

// Alert is one notification. It carries no credentials, serial numbers,
// MAC addresses, IPv6 prefixes, ONT management addresses or raw error texts:
// snapshots hold no device identifiers, poll errors are reported by kind,
// and WAN IPv4 changes include the WAN address together with its class.
type Alert struct {
	Key   string
	Level Level
	Title string // short headline, shown on the lock screen
	Facts []Fact // measured values, each on its own line
	Note  string // optional advice in one or two sentences
	At    time.Time
}

// Fact is one labelled value, such as "Rx" and "-26,50 dBm".
type Fact struct{ Label, Value string }

// severity is the badge of a problem or event; a recovery is always 🟢.
var severity = map[string]string{
	KeyAuthFailed:  "🔴",
	KeyUnreachable: "🔴",
	KeyOpticLink:   "🔴",
	KeyRxLow:       "🟡",
	KeyRxHigh:      "🟡",
	KeySoCTemp:     "🟡",
	KeyOpticTemp:   "🟡",
	KeyReboot:      "🟡",
	KeyWANIPv4:     "🔵",
	KeyTest:        "🧪",
}

func (a Alert) badge() string {
	if a.Level == LevelResolved {
		return "🟢"
	}
	if s, ok := severity[a.Key]; ok {
		return s
	}
	return "🔵"
}

// HTML renders the alert for Telegram's HTML parse mode. The first line is
// the badge and the bold title, so a lock-screen preview says what
// happened; every value is escaped.
//
//	🔴 <b>ONT Tidak Terjangkau</b>
//
//	Poll gagal: <code>2× berturut-turut</code>
//	Penyebab: <code>koneksi Telnet ke ONT gagal</code>
//
//	<i>RumahNet · 11 Des 2026 15:00:00 WIB</i>
func (a Alert) HTML() string {
	title := a.Title
	if a.Level == LevelReminder {
		title = "Masih Terjadi: " + title
	}
	lines := []string{a.badge() + " " + telegram.B(title)}
	if len(a.Facts) > 0 {
		lines = append(lines, "")
		for _, f := range a.Facts {
			lines = append(lines, telegram.Esc(f.Label)+": "+telegram.Code(f.Value))
		}
	}
	if a.Note != "" {
		lines = append(lines, "", telegram.Esc(a.Note))
	}
	lines = append(lines, "", telegram.I("RumahNet · "+stamp(a.At)))
	return strings.Join(lines, "\n")
}

var shortMonths = [...]string{"Jan", "Feb", "Mar", "Apr", "Mei", "Jun", "Jul", "Agu", "Sep", "Okt", "Nov", "Des"}

// stamp is "11 Des 2026 15:00:00 WIB" in the alert's own time zone.
func stamp(t time.Time) string {
	return fmt.Sprintf("%02d %s %d %s", t.Day(), shortMonths[t.Month()-1], t.Year(), t.Format("15:04:05 MST"))
}

// decimal writes v with prec decimals and a decimal comma, like the bot.
func decimal(v float64, prec int) string {
	return strings.Replace(strconv.FormatFloat(v, 'f', prec, 64), ".", ",", 1)
}

func dbm(v float64) string     { return decimal(v, 2) + " dBm" }
func celsius(v float64) string { return decimal(v, 0) + " °C" }

// reasons describe status.ErrorKind values in alerts and bot replies.
var reasons = map[string]string{
	status.ErrKindAuth:        "ONT menolak login",
	status.ErrKindTimeout:     "ONT tidak menjawab sebelum batas waktu",
	status.ErrKindUnreachable: "koneksi Telnet ke ONT gagal",
	status.ErrKindNoData:      "ONT tidak mengirim data",
}

// Reason describes an error kind from status.ErrorKind in Indonesian.
func Reason(kind string) string {
	if r, ok := reasons[kind]; ok {
		return r
	}
	return "tidak diketahui"
}

// Config holds thresholds and rate limits.
type Config struct {
	RxMinDBm  float64       // alert below this RxPower
	RxMaxDBm  float64       // alert above this RxPower
	SoCMaxC   float64       // alert at or above this SoC temperature
	OpticMaxC float64       // alert at or above this optical module temperature
	Cooldown  time.Duration // minimum gap between alerts of the same key
	Remind    time.Duration // repeat an unresolved problem this often; 0 disables
	FailAfter int           // consecutive failed polls before "unreachable"
}

// DefaultConfig matches the agreed defaults. Baselines on 2026-12-11 were
// RxPower -16.04 dBm, SoC 72 C, optical module 48 C.
func DefaultConfig() Config {
	return Config{
		RxMinDBm:  -25,
		RxMaxDBm:  -8,
		SoCMaxC:   82,
		OpticMaxC: 60,
		Cooldown:  30 * time.Minute,
		Remind:    6 * time.Hour,
		FailAfter: 2,
	}
}

type condition struct {
	active    bool
	announced bool
	lastSent  time.Time
}

// Engine keeps state between polls. It is not safe for concurrent use; the
// daemon calls Observe from its single poll loop.
type Engine struct {
	cfg      Config
	failures int

	uptime     int64
	haveUptime bool
	ipv4       string // previous WAN IPv4, reported on change
	ipv4Class  ont.AddressClass
	haveIPv4   bool

	conds  map[string]*condition
	events map[string]time.Time
}

// NewEngine returns an engine with no history: the first snapshot sets the
// baseline and only out-of-range conditions alert.
func NewEngine(cfg Config) *Engine {
	if cfg.FailAfter < 1 {
		cfg.FailAfter = 1
	}
	return &Engine{cfg: cfg, conds: map[string]*condition{}, events: map[string]time.Time{}}
}

// Observe records one poll result and returns the alerts to send.
func (e *Engine) Observe(at time.Time, snap *ont.Snapshot, pollErr error) []Alert {
	var out []Alert
	emit := func(a *Alert) {
		if a != nil {
			a.At = at
			out = append(out, *a)
		}
	}

	// A rejected login means the ONT answered, so it is not "unreachable".
	// The daemon backs off login attempts; this alerts once per episode with
	// no reminders, and resolves on the next successful login.
	if errors.Is(pollErr, ont.ErrAuth) {
		if c := e.conds[KeyAuthFailed]; c != nil && c.active {
			return out
		}
		emit(e.condition(at, KeyAuthFailed, true,
			Alert{Title: "Login Telnet ONT Ditolak",
				Facts: []Fact{{"Jeda login", "5 menit s.d. 6 jam, bertahap"}},
				Note:  "ONT menolak ONT_USERNAME/ONT_PASSWORD. Login dijeda agar akun ONT tidak terkunci. Perbaiki .env lalu restart layanan."},
			Alert{}))
		return out
	}
	if pollErr != nil || snap == nil {
		e.failures++
		if e.failures >= e.cfg.FailAfter {
			// The kind, not the error text: the text can carry the ONT
			// address or system details. The log keeps the full error.
			emit(e.condition(at, KeyUnreachable, true,
				Alert{Title: "ONT Tidak Terjangkau", Facts: []Fact{
					{"Poll gagal", fmt.Sprintf("%d× berturut-turut", e.failures)},
					{"Penyebab", Reason(status.ErrorKind(pollErr))},
				}},
				Alert{}))
		}
		return out
	}
	e.failures = 0
	emit(e.condition(at, KeyAuthFailed, false, Alert{}, Alert{Title: "Login Telnet ONT Berhasil Lagi"}))
	emit(e.condition(at, KeyUnreachable, false, Alert{}, Alert{Title: "ONT Pulih Normal", Note: "ONT kembali menjawab poll."}))

	if d := snap.Device; d != nil {
		if e.haveUptime && d.UptimeSeconds < e.uptime {
			emit(e.event(at, KeyReboot, Alert{
				Title: "ONT Reboot Terdeteksi",
				Facts: []Fact{{"Uptime sebelumnya", formatUptime(e.uptime)}, {"Uptime sekarang", formatUptime(d.UptimeSeconds)}},
			}))
		}
		e.uptime, e.haveUptime = d.UptimeSeconds, true
	}

	if w := snap.WAN; w != nil {
		if e.haveIPv4 && w.IPv4 != e.ipv4 {
			emit(e.event(at, KeyWANIPv4, Alert{
				Title: "Alamat IPv4 WAN Berubah",
				Facts: []Fact{
					{"Sebelumnya", formatWANIPv4(e.ipv4, e.ipv4Class)},
					{"Sekarang", formatWANIPv4(w.IPv4, w.IPv4Class)},
				},
				Note: describeClass(w.IPv4Class),
			}))
		}
		e.ipv4, e.ipv4Class, e.haveIPv4 = w.IPv4, w.IPv4Class, true
	}

	if o := snap.Optic; o != nil {
		emit(e.condition(at, KeyOpticLink, !strings.EqualFold(o.LinkStatus, "ok"),
			Alert{Title: "Link Optik Bermasalah", Facts: []Fact{{"Status link", o.LinkStatus}}},
			Alert{Title: "Link Optik Pulih", Facts: []Fact{{"Status link", o.LinkStatus}}}))
		if rx := o.RxPowerDBm; rx != nil {
			back := Alert{Title: "Sinyal Optik Kembali Normal", Facts: []Fact{{"RxPower", dbm(*rx)}}}
			emit(e.condition(at, KeyRxLow, *rx < e.cfg.RxMinDBm,
				Alert{Title: "Peringatan Redaman Optik",
					Facts: []Fact{{"RxPower", dbm(*rx)}, {"Batas bawah", dbm(e.cfg.RxMinDBm)}},
					Note:  "Sinyal terlalu lemah. Periksa konektor atau lengkungan kabel fiber."},
				back))
			emit(e.condition(at, KeyRxHigh, *rx > e.cfg.RxMaxDBm,
				Alert{Title: "Sinyal Optik Terlalu Kuat",
					Facts: []Fact{{"RxPower", dbm(*rx)}, {"Batas atas", dbm(e.cfg.RxMaxDBm)}}},
				back))
		}
	}

	if t := snap.Temps; t != nil && t.SoCC != nil {
		emit(e.condition(at, KeySoCTemp, *t.SoCC >= e.cfg.SoCMaxC,
			Alert{Title: "Suhu SoC ONT Tinggi", Facts: []Fact{{"SoC", celsius(*t.SoCC)}, {"Batas", celsius(e.cfg.SoCMaxC)}}},
			Alert{Title: "Suhu SoC ONT Kembali Normal", Facts: []Fact{{"SoC", celsius(*t.SoCC)}}}))
	}
	if opt := opticTemp(snap); opt != nil {
		emit(e.condition(at, KeyOpticTemp, *opt >= e.cfg.OpticMaxC,
			Alert{Title: "Suhu Modul Optik Tinggi", Facts: []Fact{{"Modul optik", celsius(*opt)}, {"Batas", celsius(e.cfg.OpticMaxC)}}},
			Alert{Title: "Suhu Modul Optik Kembali Normal", Facts: []Fact{{"Modul optik", celsius(*opt)}}}))
	}
	return out
}

// condition advances one condition and returns the alert to send, if any.
// Entering the bad state alerts unless the key alerted within Cooldown;
// staying bad reminds every Remind; clearing sends a recovery only if the
// problem was announced.
func (e *Engine) condition(at time.Time, key string, bad bool, problem, resolved Alert) *Alert {
	c := e.conds[key]
	if c == nil {
		c = &condition{}
		e.conds[key] = c
	}
	if !bad {
		wasAnnounced := c.active && c.announced
		c.active, c.announced = false, false
		if !wasAnnounced {
			return nil
		}
		resolved.Key, resolved.Level = key, LevelResolved
		return &resolved
	}
	c.active = true
	since := at.Sub(c.lastSent)
	switch {
	case !c.announced && (c.lastSent.IsZero() || since >= e.cfg.Cooldown):
		problem.Level = LevelProblem
	case c.announced && e.cfg.Remind > 0 && since >= e.cfg.Remind:
		problem.Level = LevelReminder
	default:
		return nil
	}
	c.announced, c.lastSent = true, at
	problem.Key = key
	return &problem
}

// event returns a one-off alert unless the same key fired within Cooldown.
func (e *Engine) event(at time.Time, key string, a Alert) *Alert {
	if last, ok := e.events[key]; ok && at.Sub(last) < e.cfg.Cooldown {
		return nil
	}
	e.events[key] = at
	a.Key, a.Level = key, LevelEvent
	return &a
}

// opticTemp prefers the board sensor and falls back to the transceiver.
func opticTemp(s *ont.Snapshot) *float64 {
	if s.Temps != nil && s.Temps.OpticC != nil {
		return s.Temps.OpticC
	}
	if s.Optic != nil {
		return s.Optic.TemperatureC
	}
	return nil
}

func describeClass(c ont.AddressClass) string {
	switch c {
	case ont.ClassRFC1918, ont.ClassRFC6598:
		return "Di balik CGNAT: tidak bisa menerima koneksi masuk dari internet."
	case ont.ClassPublic:
		return "IP publik: bisa dijangkau langsung dari internet."
	case ont.ClassNone:
		return "Tidak ada IPv4 di WAN INTERNET (PPPoE putus?)."
	default:
		return "Alamat khusus, bukan publik dan bukan CGNAT."
	}
}

// classTag is the concise class label placed in parentheses after an address.
func classTag(c ont.AddressClass) string {
	switch c {
	case ont.ClassRFC1918:
		return "CGNAT · RFC 1918"
	case ont.ClassRFC6598:
		return "CGNAT · RFC 6598"
	case ont.ClassPublic:
		return "IP publik"
	case ont.ClassNone:
		return "tidak ada"
	case ont.ClassOther:
		return "alamat khusus"
	default:
		return ""
	}
}

// formatWANIPv4 pairs the WAN IPv4 address with its class, falling back
// cleanly without empty parentheses when the address or class is absent.
func formatWANIPv4(addr string, c ont.AddressClass) string {
	addr = strings.TrimSpace(addr)
	tag := classTag(c)
	if addr == "" {
		if tag == "" || c == ont.ClassNone {
			return "tidak ada"
		}
		return tag
	}
	if tag == "" || c == ont.ClassNone {
		return addr
	}
	return addr + " (" + tag + ")"
}

// formatUptime is "8 hari 03:00:00".
func formatUptime(secs int64) string {
	d, rem := secs/86400, secs%86400
	return fmt.Sprintf("%d hari %02d:%02d:%02d", d, rem/3600, rem%3600/60, rem%60)
}
