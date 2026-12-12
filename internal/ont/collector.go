package ont

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Config is what the collector needs to reach the ONT.
type Config struct {
	Addr        string // host:port, normally 192.168.100.1:23
	Username    string
	Password    string
	DialTimeout time.Duration
	IOTimeout   time.Duration
}

// Collector polls the ONT with one short Telnet session per poll.
type Collector struct {
	cfg Config
	now func() time.Time
}

// NewCollector returns a collector that stamps snapshots with the host clock.
func NewCollector(cfg Config) *Collector { return &Collector{cfg: cfg, now: time.Now} }

// Poll logs in, runs every read command once and quits. A failed or
// unparsable command is recorded in Snapshot.Errors and the poll continues;
// a broken connection or rejected login fails the whole poll.
func (c *Collector) Poll(ctx context.Context) (*Snapshot, error) {
	start := c.now()
	s, err := Dial(ctx, c.cfg.Addr, c.cfg.DialTimeout, c.cfg.IOTimeout)
	if err != nil {
		return nil, fmt.Errorf("ont: connect %s: %w", c.cfg.Addr, err)
	}
	defer s.Close()

	if err := s.Login(c.cfg.Username, c.cfg.Password); err != nil {
		return nil, err
	}

	snap := &Snapshot{CollectedAt: start}
	steps := []struct {
		cmd   string
		parse func(string) error
	}{
		{CmdVersion, func(out string) (err error) { snap.Version, err = ParseVersion(out); return }},
		{CmdDeviceInfo, func(out string) (err error) { snap.Device, err = ParseDeviceInfo(out); return }},
		{CmdOptic, func(out string) (err error) { snap.Optic, err = ParseOptic(out); return }},
		{CmdBoardTemps, func(out string) (err error) { snap.Temps, err = ParseBoardTemperatures(out); return }},
		{CmdWANDetail, func(out string) (err error) { snap.WAN, err = ParseWANDetail(out); return }},
		{CmdPONStats, func(out string) (err error) { snap.PON, err = ParsePONStatistics(out); return }},
	}
	for _, st := range steps {
		out, err := s.Run(st.cmd)
		var cmdErr *CommandError
		switch {
		case errors.As(err, &cmdErr):
			snap.Errors = append(snap.Errors, cmdErr.Error())
			continue
		case err != nil:
			return nil, err
		}
		if err := st.parse(out); err != nil {
			snap.Errors = append(snap.Errors, err.Error())
		}
	}
	snap.DurationMS = c.now().Sub(start).Milliseconds()
	return snap, nil
}
