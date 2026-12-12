// Package store keeps poll samples and monthly PON traffic in SQLite
// (pure Go driver, so the binary still builds with CGO_ENABLED=0).
//
// Only telemetry is stored: no serial number, MAC address, credential,
// public IP address or IPv6 address ever reaches the database.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

// Options configures Open.
type Options struct {
	Path      string         // database file; its directory is created with 0700
	Retention time.Duration  // samples older than this are pruned (traffic is kept)
	Location  *time.Location // month boundaries; defaults to time.Local
}

// Store is safe for concurrent use. It holds one SQLite connection.
type Store struct {
	db        *sql.DB
	retention time.Duration
	loc       *time.Location
}

const schemaVersion = 1

const schema = `
CREATE TABLE IF NOT EXISTS samples (
	ts           INTEGER NOT NULL, -- unix seconds, host clock
	ok           INTEGER NOT NULL,
	error_kind   TEXT    NOT NULL DEFAULT '',
	poll_ms      INTEGER,
	rx_power_dbm REAL,
	tx_power_dbm REAL,
	optic_temp_c REAL,
	soc_temp_c   REAL,
	wifi_temp_c  REAL,
	uptime_sec   INTEGER,
	link_ok      INTEGER,
	behind_cgnat INTEGER,
	ipv4_class   TEXT,
	pon_rx_bytes INTEGER,
	pon_tx_bytes INTEGER
);
CREATE INDEX IF NOT EXISTS samples_ts ON samples (ts);

CREATE TABLE IF NOT EXISTS monthly_traffic (
	month           TEXT    PRIMARY KEY CHECK (month GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]'),
	rx_bytes        INTEGER NOT NULL,
	tx_bytes        INTEGER NOT NULL,
	last_raw_rx     INTEGER NOT NULL,
	last_raw_tx     INTEGER NOT NULL,
	last_uptime_sec INTEGER NOT NULL,
	resets_count    INTEGER NOT NULL DEFAULT 0,
	wraps_count     INTEGER NOT NULL DEFAULT 0,
	updated_at      INTEGER NOT NULL -- unix seconds, host clock
) WITHOUT ROWID;
`

// Pragmas run on every connection. WAL lets the dashboard read while the
// poller writes; NORMAL sync is safe with WAL; the page cache stays at 2 MiB
// and the WAL file is truncated back to 4 MiB after checkpoints.
var pragmas = []string{
	"busy_timeout(5000)",
	"journal_mode(WAL)",
	"synchronous(NORMAL)",
	"foreign_keys(1)",
	"cache_size(-2048)",
	"journal_size_limit(4194304)",
	"temp_store(MEMORY)",
}

// checkPerms is false on Windows, where Unix permission bits do not apply.
var checkPerms = runtime.GOOS != "windows"

// Open creates or opens the database, applies the schema and prunes old
// samples. On Linux the file and its WAL/SHM side files are kept at 0600.
func Open(ctx context.Context, o Options) (*Store, error) {
	if o.Path == "" || strings.ContainsAny(o.Path, "?#") {
		return nil, errors.New("store: database path must be set and must not contain '?' or '#'")
	}
	if o.Location == nil {
		o.Location = time.Local
	}
	if err := prepareFile(o.Path); err != nil {
		return nil, err
	}
	dsn := o.Path + "?_pragma=" + strings.Join(pragmas, "&_pragma=")
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open: %w", err)
	}
	db.SetMaxOpenConns(1) // SQLite has one writer; one connection also keeps RAM low
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	s := &Store{db: db, retention: o.Retention, loc: o.Location}
	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	if err := restrictSideFiles(o.Path); err != nil {
		db.Close()
		return nil, err
	}
	if _, err := s.Prune(ctx, time.Now()); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// prepareFile creates the parent directory (0700) and the database file
// (0600) before SQLite opens it, so SQLite's side files inherit 0600.
func prepareFile(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("store: create %s: %w", dir, err)
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	f.Close()
	if !checkPerms {
		return nil
	}
	return os.Chmod(path, 0o600)
}

// restrictSideFiles tightens -wal and -shm files left by an older run.
func restrictSideFiles(path string) error {
	if !checkPerms {
		return nil
	}
	for _, p := range []string{path + "-wal", path + "-shm"} {
		if err := os.Chmod(p, 0o600); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("store: %w", err)
		}
	}
	return nil
}

func (s *Store) migrate(ctx context.Context) error {
	var v int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil {
		return fmt.Errorf("store: read schema version: %w", err)
	}
	if v > schemaVersion {
		return fmt.Errorf("store: database schema %d is newer than this binary supports (%d)", v, schemaVersion)
	}
	if _, err := s.db.ExecContext(ctx, schema); err != nil {
		return fmt.Errorf("store: apply schema: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
		return fmt.Errorf("store: set schema version: %w", err)
	}
	return nil
}

// Close checkpoints the WAL and closes the database.
func (s *Store) Close() error {
	_, _ = s.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	return s.db.Close()
}

// Location returns the time zone used for month boundaries.
func (s *Store) Location() *time.Location { return s.loc }

// InsertSample appends one poll sample.
func (s *Store) InsertSample(ctx context.Context, x Sample) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO samples (
		ts, ok, error_kind, poll_ms, rx_power_dbm, tx_power_dbm, optic_temp_c, soc_temp_c,
		wifi_temp_c, uptime_sec, link_ok, behind_cgnat, ipv4_class, pon_rx_bytes, pon_tx_bytes
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		x.At.Unix(), x.OK, string(x.ErrorKind), x.PollMS,
		x.RxPowerDBm, x.TxPowerDBm, x.OpticTempC, x.SoCTempC, x.WiFiTempC,
		x.UptimeSec, x.LinkOK, x.BehindCGNAT, nullString(string(x.IPv4Class)),
		u64ptr(x.PONRxBytes), u64ptr(x.PONTxBytes))
	if err != nil {
		return fmt.Errorf("store: insert sample: %w", err)
	}
	return nil
}

// Prune deletes samples older than the retention period. A zero retention
// keeps everything.
func (s *Store) Prune(ctx context.Context, now time.Time) (int64, error) {
	if s.retention <= 0 {
		return 0, nil
	}
	res, err := s.db.ExecContext(ctx, "DELETE FROM samples WHERE ts < ?", now.Add(-s.retention).Unix())
	if err != nil {
		return 0, fmt.Errorf("store: prune: %w", err)
	}
	return res.RowsAffected()
}

// CountSamples returns the number of stored samples.
func (s *Store) CountSamples(ctx context.Context) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM samples").Scan(&n)
	return n, err
}

// AddTraffic folds one counter reading into the monthly totals in a single
// transaction. The month comes from at in the store's time zone. The newest
// row carries the baseline (last raw counters and uptime), so a restarted
// collector continues where it stopped, and a new month starts a new row
// while the previous month stays archived untouched. A reading whose month
// is older than the newest row (host clock went back) is added to the
// newest row instead of reopening an archived month.
func (s *Store) AddTraffic(ctx context.Context, at time.Time, c Counters) (TrafficUpdate, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return TrafficUpdate{}, fmt.Errorf("store: begin: %w", err)
	}
	defer tx.Rollback()

	upd := TrafficUpdate{Month: at.In(s.loc).Format("2006-01"), Step: StepFirst}
	var resets, wraps int64
	prev, found, err := latestBaseline(ctx, tx)
	if err != nil {
		return TrafficUpdate{}, err
	}
	if found {
		reboot := rebooted(prev, c, at)
		var rxStep, txStep Step
		upd.RxDelta, rxStep = counterDelta(prev.rawRx, c.RxBytes, reboot)
		upd.TxDelta, txStep = counterDelta(prev.rawTx, c.TxBytes, reboot)
		upd.Step = StepNormal
		for _, st := range []Step{rxStep, txStep} {
			if st == StepWrap {
				wraps++
			}
			if st == StepAnomaly || (st == StepWrap && upd.Step == StepNormal) {
				upd.Step = st
			}
		}
		if reboot {
			resets, upd.Step = 1, StepReset
		}
	}

	if found && upd.Month <= prev.month {
		upd.Month = prev.month
		_, err = tx.ExecContext(ctx, `UPDATE monthly_traffic SET
			rx_bytes = rx_bytes + ?, tx_bytes = tx_bytes + ?,
			last_raw_rx = ?, last_raw_tx = ?, last_uptime_sec = ?,
			resets_count = resets_count + ?, wraps_count = wraps_count + ?, updated_at = ?
			WHERE month = ?`,
			int64(upd.RxDelta), int64(upd.TxDelta), int64(c.RxBytes), int64(c.TxBytes), c.UptimeSec,
			resets, wraps, at.Unix(), upd.Month)
	} else {
		_, err = tx.ExecContext(ctx, `INSERT INTO monthly_traffic (
			month, rx_bytes, tx_bytes, last_raw_rx, last_raw_tx, last_uptime_sec,
			resets_count, wraps_count, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			upd.Month, int64(upd.RxDelta), int64(upd.TxDelta), int64(c.RxBytes), int64(c.TxBytes), c.UptimeSec,
			resets, wraps, at.Unix())
	}
	if err != nil {
		return TrafficUpdate{}, fmt.Errorf("store: write traffic: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return TrafficUpdate{}, fmt.Errorf("store: commit: %w", err)
	}
	return upd, nil
}

// latestBaseline reads the raw counters stored on the newest month row.
func latestBaseline(ctx context.Context, tx *sql.Tx) (baseline, bool, error) {
	var b baseline
	var rx, txb, updated int64
	err := tx.QueryRowContext(ctx, `SELECT month, last_raw_rx, last_raw_tx, last_uptime_sec, updated_at
		FROM monthly_traffic ORDER BY month DESC LIMIT 1`).Scan(&b.month, &rx, &txb, &b.uptime, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return b, false, nil
	}
	if err != nil {
		return b, false, fmt.Errorf("store: read baseline: %w", err)
	}
	b.rawRx, b.rawTx, b.at = uint64(rx), uint64(txb), time.Unix(updated, 0)
	return b, true, nil
}

// Months returns up to limit months, newest first.
func (s *Store) Months(ctx context.Context, limit int) ([]Month, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT month, rx_bytes, tx_bytes, resets_count, wraps_count, updated_at
		FROM monthly_traffic ORDER BY month DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("store: read traffic: %w", err)
	}
	defer rows.Close()
	var out []Month
	for rows.Next() {
		var m Month
		var rx, tx, updated int64
		if err := rows.Scan(&m.Month, &rx, &tx, &m.Resets, &m.Wraps, &updated); err != nil {
			return nil, fmt.Errorf("store: read traffic: %w", err)
		}
		m.RxBytes, m.TxBytes, m.UpdatedAt = uint64(rx), uint64(tx), time.Unix(updated, 0)
		out = append(out, m)
	}
	return out, rows.Err()
}

// Point is one bucket of the trend chart. Nil means no data in the bucket.
type Point struct {
	At         time.Time `json:"t"`
	RxPowerDBm *float64  `json:"rx_power_dbm"`
	SoCTempC   *float64  `json:"soc_temp_c"`
	OpticTempC *float64  `json:"optic_temp_c"`
}

// History averages the successful samples in [from, to) into buckets of
// width step. Buckets without samples are left out; the caller draws a gap.
func (s *Store) History(ctx context.Context, from, to time.Time, step time.Duration) ([]Point, error) {
	sec := int64(step / time.Second)
	if sec < 1 {
		return nil, errors.New("store: history step must be at least one second")
	}
	rows, err := s.db.QueryContext(ctx, `SELECT (ts / ?) * ? AS bucket,
			AVG(rx_power_dbm), AVG(soc_temp_c), AVG(optic_temp_c)
		FROM samples WHERE ts >= ? AND ts < ? AND ok = 1
		GROUP BY bucket ORDER BY bucket`, sec, sec, from.Unix(), to.Unix())
	if err != nil {
		return nil, fmt.Errorf("store: read history: %w", err)
	}
	defer rows.Close()
	var out []Point
	for rows.Next() {
		var b int64
		var rx, soc, optic sql.NullFloat64
		if err := rows.Scan(&b, &rx, &soc, &optic); err != nil {
			return nil, fmt.Errorf("store: read history: %w", err)
		}
		out = append(out, Point{At: time.Unix(b, 0), RxPowerDBm: floatPtr(rx), SoCTempC: floatPtr(soc), OpticTempC: floatPtr(optic)})
	}
	return out, rows.Err()
}

func floatPtr(v sql.NullFloat64) *float64 {
	if !v.Valid {
		return nil
	}
	f := v.Float64
	return &f
}

func nullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// u64ptr stores a counter as SQLite INTEGER (int64). Counters never get near
// 2^63, and the bit pattern round-trips through uint64 regardless.
func u64ptr(v *uint64) any {
	if v == nil {
		return nil
	}
	return int64(*v)
}
