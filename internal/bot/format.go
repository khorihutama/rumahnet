package bot

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/khorihutama/rumahnet/internal/alert"
	"github.com/khorihutama/rumahnet/internal/ont"
	"github.com/khorihutama/rumahnet/internal/status"
	"github.com/khorihutama/rumahnet/internal/store"
	"github.com/khorihutama/rumahnet/internal/telegram"
)

// Replies use Telegram's HTML parse mode, in Indonesian, with numbers
// written the Indonesian way (decimal comma) and times as 24-hour HH:MM:SS
// in the host time zone. Every value passes through telegram.Esc, B, I or
// Code. Replies never contain the ONT management address, MAC addresses,
// the IPv6 prefix or raw error texts: WAN IPv4 is shown with its class on
// /status, IPv6 as on or off, and poll errors by kind.

var (
	esc  = telegram.Esc
	bold = telegram.B
	ital = telegram.I
	code = telegram.Code
)

// kv is "Label: <code>value</code>".
func kv(label, value string) string { return esc(label) + ": " + code(value) }

func (b *Bot) help(context.Context) string {
	var w lines
	w.add(bold("🏠 RumahNet Command Center"))
	w.add(esc("Pantau ONT rumah dari Telegram. Jawaban diambil dari data collector; bot hanya membaca dan tidak membuka sesi Telnet ke ONT."))
	w.add("")
	for _, c := range menu {
		w.add(code("/"+c.Command) + " " + esc(c.Description))
	}
	w.add("")
	w.add(ital("Atau ketuk tombol di bawah."))
	return w.String()
}

var healthWords = map[string]string{
	"ok":              "normal",
	"starting":        "menunggu poll pertama",
	"auth_failed":     "login Telnet ONT ditolak",
	"ont_unreachable": "ONT tidak terjangkau",
	"stale":           "data usang",
}

var gapWords = map[string]string{
	"first_sample":    "menunggu dua poll berturut-turut",
	"rebooted":        "ONT baru reboot, dihitung lagi di poll berikutnya",
	"counter_anomaly": "counter ONT turun tidak wajar, dilewati",
	"clock":           "jam host bergeser, dilewati",
	"gap":             "jeda antar-poll terlalu panjang",
	"implausible":     "nilai melebihi kapasitas link, dilewati",
	"no_sample":       "poll terakhir gagal atau tanpa counter",
}

func healthWord(h string) string {
	if w, ok := healthWords[h]; ok {
		return w
	}
	return h
}

// badge is 🔴 when the ONT cannot be read or the optical link is down, 🟡
// when the data is old or partial or a value is outside its alert limit,
// and 🟢 otherwise.
func (b *Bot) badge(st status.State) string {
	switch st.Health {
	case "auth_failed", "ont_unreachable":
		return "🔴"
	case "ok":
	default:
		return "🟡"
	}
	snap := st.Snapshot
	if st.Stale || snap == nil || len(snap.Errors) > 0 {
		return "🟡"
	}
	if o := snap.Optic; o != nil && !strings.EqualFold(o.LinkStatus, "ok") {
		return "🔴"
	}
	if b.rxOutOfRange(snap.Optic) {
		return "🟡"
	}
	if t := snap.Temps; t != nil && ((t.SoCC != nil && *t.SoCC >= b.o.Limits.SoCMaxC) || (t.OpticC != nil && *t.OpticC >= b.o.Limits.OpticMaxC)) {
		return "🟡"
	}
	return "🟢"
}

func (b *Bot) rxOutOfRange(o *ont.Optic) bool {
	return o != nil && o.RxPowerDBm != nil && (*o.RxPowerDBm < b.o.Limits.RxMinDBm || *o.RxPowerDBm > b.o.Limits.RxMaxDBm)
}

func (b *Bot) statusText(context.Context) string {
	st := b.o.Status.Current()
	now := b.o.Now()
	var w lines
	w.add(b.badge(st) + " " + bold("Status RumahNet"))
	health := kv("Kesehatan", healthWord(st.Health))
	if st.LastErrorKind != "" && st.Health != "auth_failed" {
		health += " · " + esc(alert.Reason(st.LastErrorKind))
	}
	w.add(health)
	snap := st.Snapshot
	if snap == nil {
		w.add(esc("Belum ada sampel yang berhasil."))
		return w.String()
	}
	if st.Stale {
		w.add("⚠️ " + bold("Data usang") + esc(", bukan kondisi sekarang."))
	}
	if len(snap.Errors) > 0 {
		w.add("⚠️ " + code(strconv.Itoa(len(snap.Errors))) + esc(" bagian data gagal dibaca."))
	}

	w.add("")
	w.add(bold("Koneksi & Kecepatan"))
	if o := snap.Optic; o != nil {
		w.add(kv("Link optik", orDash(o.LinkStatus)))
	}
	if wan := snap.WAN; wan != nil {
		w.add(kv("WAN", orDash(wan.Status)))
		w.add(wanIPv4Line(wan))
		w.add(kv("IPv6", onOff(wan.HasIPv6Prefix)))
	}
	w.add(speedLine(st))

	w.add("")
	w.add(bold("Optik & Perangkat"))
	if o := snap.Optic; o != nil {
		w.add(kv("Rx", num(o.RxPowerDBm, 2)+" dBm") + " · " + kv("Tx", num(o.TxPowerDBm, 2)+" dBm"))
		if b.rxOutOfRange(o) {
			w.add("⚠️ " + esc("Rx di luar batas ") + code(num(&b.o.Limits.RxMinDBm, 0)+" s.d. "+num(&b.o.Limits.RxMaxDBm, 0)+" dBm"))
		}
	}
	if t := snap.Temps; t != nil {
		w.add(kv("Suhu SoC", num(t.SoCC, 1)+" °C") + " · " + kv("optik", num(t.OpticC, 1)+" °C"))
	}
	if d := snap.Device; d != nil {
		w.add(kv("Uptime ONT", duration(time.Duration(d.UptimeSeconds)*time.Second)))
	}

	w.add("")
	w.add(ital("Sampel " + stamp(snap.CollectedAt) + " · " + ago(now, snap.CollectedAt)))
	return w.String()
}

func onOff(on bool) string {
	if on {
		return "aktif"
	}
	return "tidak aktif"
}

func wanClassLabel(c ont.AddressClass, behindCGNAT bool) string {
	switch c {
	case ont.ClassRFC1918:
		return "CGNAT (RFC 1918)"
	case ont.ClassRFC6598:
		return "CGNAT (RFC 6598)"
	case ont.ClassPublic:
		return "IP publik"
	case ont.ClassOther:
		return "alamat khusus"
	case ont.ClassNone:
		return ""
	default:
		if behindCGNAT {
			return "di balik CGNAT"
		}
		return ""
	}
}

// wanIPv4Line formats the WAN IPv4 address alongside its class for /status,
// without empty parentheses or dangling separators when the address is absent.
func wanIPv4Line(wan *ont.WAN) string {
	addr := strings.TrimSpace(wan.IPv4)
	label := wanClassLabel(wan.IPv4Class, wan.BehindCGNAT)
	if addr == "" {
		if label == "" {
			return kv("IPv4", "tidak ada")
		}
		return kv("IPv4", "—") + esc(" · "+label)
	}
	line := kv("IPv4", addr)
	if label != "" {
		line += esc(" · " + label)
	}
	return line
}

// speedLine is the average over the last poll window, labelled with its
// length because it is not an instantaneous speed.
func speedLine(st status.State) string {
	if st.Throughput == nil {
		reason := gapWords[st.ThroughputGap]
		if reason == "" {
			reason = "belum tersedia"
		}
		return kv("Kecepatan", "—") + " " + ital("("+reason+")")
	}
	return "⬇️ " + code(speed(st.RxBps)) + "  ⬆️ " + code(speed(st.TxBps)) + "  " +
		ital(fmt.Sprintf("rata-rata ~%d dtk", int(st.WindowSec+0.5)))
}

func (b *Bot) trafficText(ctx context.Context) string {
	head := bold("📈 Trafik Bulanan")
	if b.o.Store == nil {
		return head + "\n🔴 " + esc("Database tidak tersedia.")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ms, err := b.o.Store.Months(ctx, 7)
	if err != nil {
		b.o.Log.Error("telegram traffic read", "err", err)
		return head + "\n🔴 " + esc("Gagal membaca data trafik dari database.")
	}
	current := b.o.Now().In(b.o.Store.Location()).Format("2006-01")
	var w lines
	w.add(head)
	w.add(ital(monthLabel(current) + " · counter PON"))
	w.add("")
	var archive []store.Month
	var updated time.Time
	found := false
	for _, m := range ms {
		switch {
		case m.Month == current:
			found = true
			w.add("⬇️ " + kv("Unduh", size(m.RxBytes)))
			w.add("⬆️ " + kv("Unggah", size(m.TxBytes)))
			w.add("∑ " + kv("Total", size(m.RxBytes+m.TxBytes)))
			if m.Resets > 0 || m.Wraps > 0 {
				w.add("🔄 " + kv("Dikoreksi", fmt.Sprintf("%d× reboot ONT · %d× counter wrap", m.Resets, m.Wraps)))
			}
			updated = m.UpdatedAt
		case m.Month < current && len(archive) < 6:
			archive = append(archive, m)
		}
	}
	if !found {
		w.add(esc("Belum ada trafik yang terhitung bulan ini."))
	}
	if len(archive) > 0 {
		w.add("")
		w.add(bold("Arsip"))
		for _, m := range archive {
			w.add(kv(monthLabel(m.Month), size(m.RxBytes+m.TxBytes)) + " " +
				esc("(⬇️ "+size(m.RxBytes)+" · ⬆️ "+size(m.TxBytes)+")"))
		}
	}
	if found {
		w.add("")
		w.add(ital("Diperbarui " + stamp(updated)))
	}
	return w.String()
}

func (b *Bot) historyText(ctx context.Context) string {
	head := bold("🕒 Ringkasan 24 Jam")
	if b.o.Store == nil {
		return head + "\n🔴 " + esc("Database tidak tersedia.")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	now := b.o.Now()
	sum, err := b.o.Store.Summarize(ctx, now.Add(-24*time.Hour), now.Add(time.Second))
	if err != nil {
		b.o.Log.Error("telegram history read", "err", err)
		return head + "\n🔴 " + esc("Gagal membaca riwayat dari database.")
	}
	var w lines
	w.add(head)
	if sum.Samples == 0 {
		w.add(esc("Belum ada sampel dalam 24 jam terakhir."))
		return w.String()
	}
	w.add("")
	w.add(kv("Sampel", count(sum.Samples)) + " · " + kv("gagal", count(sum.Failed)) + " · " + kv("sebagian", count(sum.Partial)))
	w.add(kv("Rx optik", span(sum.RxPowerMin, sum.RxPowerMax, 2, " dBm")))
	w.add(kv("Suhu SoC", span(sum.SoCMin, sum.SoCMax, 1, " °C")))
	w.add(kv("Suhu modul optik", span(sum.OpticMin, sum.OpticMax, 1, " °C")))
	if sum.Pairs == 0 {
		w.add(kv("Kecepatan", "—") + " " + ital("(belum ada dua poll berturut-turut yang valid)"))
	} else {
		w.add("⬇️ " + kv("Rata-rata", speed(sum.RxAvgBps)) + " · " + kv("puncak", speed(sum.RxPeakBps)))
		w.add("⬆️ " + kv("Rata-rata", speed(sum.TxAvgBps)) + " · " + kv("puncak", speed(sum.TxPeakBps)))
	}
	w.add("")
	w.add(ital("24 jam hingga " + stamp(now) + " · puncak = rata-rata per poll"))
	return w.String()
}

func (b *Bot) healthText(ctx context.Context) string {
	st := b.o.Status.Current()
	now := b.o.Now()
	var w lines
	w.add(bold("💚 Kesehatan Sistem"))
	w.add("")
	w.add(esc("Collector: ") + b.badge(st) + " " + code(healthWord(st.Health)))
	w.add(kv("Poll", count(int64(st.Polls))) + " · " + kv("gagal", count(int64(st.Failures))))
	if !st.LastPollAt.IsZero() {
		last := kv("Poll terakhir", clock(st.LastPollAt))
		if !st.LastOKAt.IsZero() {
			last += " · " + kv("berhasil", clock(st.LastOKAt))
		}
		w.add(last)
	}
	if st.LastErrorKind != "" {
		w.add(kv("Error terakhir", alert.Reason(st.LastErrorKind)))
	}
	w.add(kv("Versi", b.o.Version))
	w.add(kv("Uptime proses", duration(now.Sub(b.o.Started))))
	w.add(kv("SQLite", b.dbHealth(ctx)))
	return w.String()
}

func (b *Bot) dbHealth(ctx context.Context) string {
	if b.o.Store == nil {
		return "error (" + errNoStore.Error() + ")"
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := b.o.Store.Ping(ctx); err != nil {
		b.o.Log.Error("telegram health: database", "err", err)
		return "error"
	}
	n, err := b.o.Store.CountSamples(ctx)
	if err != nil {
		b.o.Log.Error("telegram health: database", "err", err)
		return "error"
	}
	return "ok · " + count(n) + " sampel"
}

type lines []string

func (l *lines) add(s string)  { *l = append(*l, s) }
func (l lines) String() string { return strings.Join(l, "\n") }

func clock(t time.Time) string { return t.Local().Format("15:04:05") }

// stamp is clock with the zone, such as "12:00:00 WIB", for footers.
func stamp(t time.Time) string { return t.Local().Format("15:04:05 MST") }

func ago(now, t time.Time) string {
	sec := int(now.Sub(t).Seconds())
	switch {
	case sec < 1:
		return "baru saja"
	case sec < 60:
		return fmt.Sprintf("%d detik lalu", sec)
	case sec < 3600:
		return fmt.Sprintf("%d menit lalu", sec/60)
	default:
		return fmt.Sprintf("%d jam lalu", sec/3600)
	}
}

func duration(d time.Duration) string {
	sec := int64(d.Seconds())
	days, h, m := sec/86400, sec%86400/3600, sec%3600/60
	switch {
	case days > 0:
		return fmt.Sprintf("%d hari %d jam", days, h)
	case h > 0:
		return fmt.Sprintf("%d jam %d menit", h, m)
	default:
		return fmt.Sprintf("%d menit", m)
	}
}

// decimal writes v with prec decimals and a decimal comma.
func decimal(v float64, prec int) string {
	return strings.Replace(strconv.FormatFloat(v, 'f', prec, 64), ".", ",", 1)
}

func num(v *float64, prec int) string {
	if v == nil {
		return "-"
	}
	return decimal(*v, prec)
}

func span(lo, hi *float64, prec int, unit string) string {
	if lo == nil || hi == nil {
		return "-"
	}
	return decimal(*lo, prec) + " s.d. " + decimal(*hi, prec) + unit
}

// speed writes bits per second as Mbps, Kbps or bps.
func speed(bps float64) string {
	switch {
	case bps >= 1e6:
		return decimal(bps/1e6, 2) + " Mbps"
	case bps >= 1e3:
		return decimal(bps/1e3, 1) + " Kbps"
	default:
		return decimal(bps, 0) + " bps"
	}
}

// size uses binary units like the dashboard.
func size(n uint64) string {
	units := []string{"B", "KiB", "MiB", "GiB", "TiB"}
	v, i := float64(n), 0
	for v >= 1024 && i < len(units)-1 {
		v /= 1024
		i++
	}
	if i == 0 {
		return strconv.FormatUint(n, 10) + " B"
	}
	return decimal(v, 2) + " " + units[i]
}

// count groups thousands with a dot: 43.200.
func count(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "." + s[i:]
	}
	if neg {
		s = "-" + s
	}
	return s
}

var monthNames = [...]string{"Januari", "Februari", "Maret", "April", "Mei", "Juni", "Juli",
	"Agustus", "September", "Oktober", "November", "Desember"}

func monthLabel(key string) string {
	t, err := time.Parse("2006-01", key)
	if err != nil {
		return key
	}
	return monthNames[t.Month()-1] + " " + strconv.Itoa(t.Year())
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
