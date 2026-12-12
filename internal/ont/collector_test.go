package ont

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/khorihutama/rumahnet/internal/ont/onttest"
)

func newTestCollector(srv *onttest.Server, io time.Duration) *Collector {
	return NewCollector(Config{
		Addr:        srv.Addr,
		Username:    srv.User,
		Password:    srv.Pass,
		DialTimeout: time.Second,
		IOTimeout:   io,
	})
}

// waitQuit waits for the fake server to record "quit" as the last command.
func waitQuit(t *testing.T, srv *onttest.Server) []string {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		cmds := srv.Commands()
		if n := len(cmds); n > 0 && cmds[n-1] == "quit" {
			return cmds
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("server never received quit; commands: %q", srv.Commands())
	return nil
}

func TestPollFullSession(t *testing.T) {
	srv := onttest.Start(t)
	fixed := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	c := newTestCollector(srv, 2*time.Second)
	c.now = func() time.Time { return fixed }

	snap, err := c.Poll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !snap.Complete() {
		t.Fatalf("errors: %v", snap.Errors)
	}
	if !snap.CollectedAt.Equal(fixed) {
		t.Fatalf("CollectedAt = %v, want host clock %v", snap.CollectedAt, fixed)
	}
	if snap.Device.Model != "HG8245W5-6T" || *snap.Optic.RxPowerDBm != -16.04 || *snap.Temps.SoCC != 72 ||
		snap.WAN.IPv4 != "10.0.2.111" || !snap.WAN.BehindCGNAT || snap.PON.TxOctets != 2521621067 ||
		snap.Version.MainSoftware != "V5R020C10S246" {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}

	cmds := waitQuit(t, srv)
	want := append(ReadCommands(), "quit")
	if !slices.Equal(cmds, want) {
		t.Fatalf("commands sent:\n%q\nwant:\n%q", cmds, want)
	}
}

func TestPollAnswersEveryNegotiationWithRefusal(t *testing.T) {
	srv := onttest.Start(t)
	if _, err := newTestCollector(srv, 2*time.Second).Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitQuit(t, srv)
	want := [][3]byte{
		{255, 254, 1},  // DONT ECHO
		{255, 254, 3},  // DONT SGA
		{255, 252, 24}, // WONT TTYPE
		{255, 252, 31}, // WONT NAWS
	}
	if got := srv.Replies(); !slices.Equal(got, want) {
		t.Fatalf("negotiation replies = %v, want %v", got, want)
	}
}

func TestPollSnapshotJSONHasNoIdentifiers(t *testing.T) {
	srv := onttest.Start(t)
	snap, err := newTestCollector(srv, 2*time.Second).Poll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(snap)
	js := string(b)
	for _, leak := range []string{"REDACTED", "XX:XX", "fe80", "HW-BOB", "00259E", srv.Pass, srv.User} {
		if strings.Contains(js, leak) {
			t.Fatalf("snapshot JSON contains %q: %s", leak, js)
		}
	}
}

func TestPollRecordsCommandErrorAndContinues(t *testing.T) {
	srv := onttest.Start(t, func(s *onttest.Server) {
		delete(s.Responses, CmdBoardTemps) // ONT answers ERROR::Command is not existed
		s.Responses[CmdOptic] = "LinkStatus  : ok\nRxPower      : garbage (dBm)\n\nsuccess!\n"
	})

	snap, err := newTestCollector(srv, 2*time.Second).Poll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.Temps != nil || snap.Optic != nil {
		t.Fatalf("failed sections should be nil: temps=%v optic=%v", snap.Temps, snap.Optic)
	}
	if len(snap.Errors) != 2 || !strings.Contains(snap.Errors[0], "not a number") || !strings.Contains(snap.Errors[1], "Command is not existed") {
		t.Fatalf("errors = %q", snap.Errors)
	}
	if snap.WAN == nil || snap.PON == nil {
		t.Fatal("later commands should still run")
	}
	waitQuit(t, srv)
}

func TestPollWrongPassword(t *testing.T) {
	srv := onttest.Start(t)
	c := newTestCollector(srv, 2*time.Second)
	c.cfg.Password = "wrong-secret-value"
	_, err := c.Poll(context.Background())
	if !errors.Is(err, ErrAuth) {
		t.Fatalf("err = %v, want ErrAuth", err)
	}
	if strings.Contains(err.Error(), "wrong-secret-value") {
		t.Fatal("password leaked into error")
	}
	srv.Close() // wait for the server to see the hang-up
	if n := srv.LoginAttempts(); n != 1 {
		t.Fatalf("login attempts = %d, want 1", n)
	}
	// "quit" at the Login: prompt would be one more failed login.
	if got := srv.UnauthenticatedLines(); len(got) != 0 {
		t.Fatalf("client sent %q at the Login: prompt after a failed login", got)
	}
}

func TestPollNoLoginPromptTimesOutWithoutQuit(t *testing.T) {
	srv := onttest.Start(t, func(s *onttest.Server) { s.NoLogin = true })
	start := time.Now()
	_, err := newTestCollector(srv, 300*time.Millisecond).Poll(context.Background())
	if err == nil || !strings.Contains(err.Error(), "another Telnet session") {
		t.Fatalf("err = %v", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("took %v, timeout not enforced", d)
	}
	srv.Close()
	if got := srv.UnauthenticatedLines(); len(got) != 0 {
		t.Fatalf("client sent %q before authenticating", got)
	}
}

func TestPollRefusesControlCharactersInCredentials(t *testing.T) {
	for _, tc := range []struct{ user, pass string }{
		{"test-user", "pass\r\nreboot"},
		{"test-user", "pass\nsave"},
		{"test-user", "pa\x00ss"},
		{"test-user", "pa\xffss"},
		{"test\ruser", "test-pass"},
		{"test-user", "tab\there"},
		{"test-user", "del\x7f"},
	} {
		srv := onttest.Start(t)
		c := newTestCollector(srv, time.Second)
		c.cfg.Username, c.cfg.Password = tc.user, tc.pass
		_, err := c.Poll(context.Background())
		if !errors.Is(err, ErrInvalidCredential) {
			t.Fatalf("%q/%q: err = %v, want ErrInvalidCredential", tc.user, tc.pass, err)
		}
		if strings.Contains(err.Error(), "reboot") || strings.Contains(err.Error(), "pass") {
			t.Fatalf("credential leaked into error: %v", err)
		}
		srv.Close()
		if srv.LoginAttempts() != 0 || len(srv.Commands()) != 0 || len(srv.UnauthenticatedLines()) != 0 {
			t.Fatalf("%q/%q: bytes reached the ONT", tc.user, tc.pass)
		}
	}
}

func TestValidateCredential(t *testing.T) {
	for _, ok := range []string{"", "telecomadmin", "p@ss #word!", "ünïcödé", "~`!$%^&*()_+-=[]{}|;':\",./<>?"} {
		if err := ValidateCredential(ok); err != nil {
			t.Errorf("ValidateCredential(%q) = %v", ok, err)
		}
	}
	for _, bad := range []string{"a\rb", "a\nb", "a\x00b", "a\xffb", "\x1b[0m", "a\x7f"} {
		if err := ValidateCredential(bad); !errors.Is(err, ErrInvalidCredential) {
			t.Errorf("ValidateCredential(%q) = %v, want ErrInvalidCredential", bad, err)
		}
	}
}

func TestPollHungCommandTimesOutAndStillQuits(t *testing.T) {
	srv := onttest.Start(t, func(s *onttest.Server) { s.Hang[CmdOptic] = true })
	_, err := newTestCollector(srv, 300*time.Millisecond).Poll(context.Background())
	if err == nil || !strings.Contains(err.Error(), CmdOptic) {
		t.Fatalf("err = %v, want timeout on %s", err, CmdOptic)
	}
	cmds := waitQuit(t, srv)
	if !slices.Contains(cmds, CmdOptic) {
		t.Fatalf("commands = %q", cmds)
	}
}

func TestPollServerHangsUp(t *testing.T) {
	srv := onttest.Start(t, func(s *onttest.Server) { s.HangUp = true })
	if _, err := newTestCollector(srv, time.Second).Poll(context.Background()); err == nil {
		t.Fatal("want error when the ONT closes the connection")
	}
}

func TestPollConnectRefused(t *testing.T) {
	srv := onttest.Start(t)
	addr := srv.Addr
	srv.Close()
	c := NewCollector(Config{Addr: addr, Username: "u", Password: "p", DialTimeout: time.Second, IOTimeout: time.Second})
	_, err := c.Poll(context.Background())
	if err == nil || !strings.Contains(err.Error(), "connect") {
		t.Fatalf("err = %v", err)
	}
}

func TestPollContextCancel(t *testing.T) {
	srv := onttest.Start(t, func(s *onttest.Server) { s.Hang[CmdVersion] = true })
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := newTestCollector(srv, 10*time.Second).Poll(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want deadline exceeded", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("cancel took %v", d)
	}
	waitQuit(t, srv)
}

func TestRunRejectsCommandsOutsideAllowlist(t *testing.T) {
	srv := onttest.Start(t)
	s, err := Dial(context.Background(), srv.Addr, time.Second, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Login(srv.User, srv.Pass); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []string{"reboot", "save", "set wlan basic", "reset", "restore manufactory", "delete x", "display current-configuration", "display sn", "quit", "display version\r\nreboot"} {
		if _, err := s.Run(cmd); !errors.Is(err, ErrNotAllowed) {
			t.Fatalf("Run(%q) err = %v, want ErrNotAllowed", cmd, err)
		}
	}
	if got := srv.Commands(); len(got) != 0 {
		t.Fatalf("rejected commands reached the ONT: %q", got)
	}
}

func TestReadCommandsAreDisplayOnly(t *testing.T) {
	for _, c := range ReadCommands() {
		if !strings.HasPrefix(c, "display ") || strings.ContainsAny(c, "\r\n;|") {
			t.Fatalf("allowlist entry %q is not a plain display command", c)
		}
	}
}
