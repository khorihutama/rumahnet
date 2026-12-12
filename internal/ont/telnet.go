package ont

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Telnet protocol bytes (RFC 854).
const (
	telnetSE   = 240
	telnetSB   = 250
	telnetWILL = 251
	telnetWONT = 252
	telnetDO   = 253
	telnetDONT = 254
	telnetIAC  = 255
)

const (
	prompt       = "WAP>" // no trailing space
	loginPrompt  = "Login:"
	passPrompt   = "Password:"
	maxReplySize = 256 << 10
	quitTimeout  = 2 * time.Second
)

var (
	// ErrAuth means the ONT asked for credentials again after the password.
	ErrAuth = errors.New("ont: login rejected")
	// ErrNotAllowed is returned for any command outside the read-only allowlist.
	ErrNotAllowed = errors.New("ont: command is not on the read-only allowlist")
	// ErrReplyTooLarge guards memory if the ONT never prints its prompt.
	ErrReplyTooLarge = errors.New("ont: reply exceeds size limit")
	// ErrInvalidCredential means a username or password holds a byte that
	// would end the Telnet line early or be read as a protocol command.
	ErrInvalidCredential = errors.New("ont: credential contains a control character or the Telnet IAC byte")
)

// ValidateCredential rejects control characters (CR, LF, NUL and the rest
// below 0x20), DEL and the Telnet IAC byte 0xFF. A CR or LF in a password
// would send an extra line to the ONT before the read-only allowlist applies.
func ValidateCredential(v string) error {
	for i := 0; i < len(v); i++ {
		if b := v[i]; b < 0x20 || b == 0x7f || b == telnetIAC {
			return ErrInvalidCredential
		}
	}
	return nil
}

// CommandError is an "ERROR::..." reply. The session is still usable.
type CommandError struct {
	Command string
	Message string
}

func (e *CommandError) Error() string { return fmt.Sprintf("%q: ONT replied %q", e.Command, e.Message) }

// Session is one Telnet login on the ONT. The ONT allows a single session at
// a time, so always defer Close: it frees the slot.
type Session struct {
	ctx       context.Context
	conn      net.Conn
	r         *bufio.Reader
	ioTimeout time.Duration
	stop      func() bool
	refused   map[[2]byte]bool
	authed    bool // set once "WAP>" follows the password
	closeOnce sync.Once

	mu      sync.Mutex // orders the cancel callback against Close
	closing bool
}

// Dial connects to the ONT. dialTimeout bounds the TCP connect; ioTimeout
// bounds each prompt wait. Cancelling ctx aborts pending I/O.
func Dial(ctx context.Context, addr string, dialTimeout, ioTimeout time.Duration) (*Session, error) {
	d := net.Dialer{Timeout: dialTimeout}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	s := &Session{
		ctx:       ctx,
		conn:      conn,
		r:         bufio.NewReaderSize(conn, 4096),
		ioTimeout: ioTimeout,
		refused:   make(map[[2]byte]bool),
	}
	s.stop = context.AfterFunc(ctx, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.closing { // Close needs a fresh deadline to send quit
			_ = conn.SetDeadline(time.Unix(1, 0))
		}
	})
	return s, nil
}

// Login answers the Login:/Password: prompts and waits for "WAP>". The
// "Password is default value" banner that follows is expected and ignored.
// Credentials never appear in returned errors, and credentials holding
// control characters are refused before anything is sent.
func (s *Session) Login(user, pass string) error {
	if ValidateCredential(user) != nil || ValidateCredential(pass) != nil {
		return ErrInvalidCredential
	}
	if _, _, err := s.readUntil(loginPrompt); err != nil {
		return fmt.Errorf("ont: no %s prompt (another Telnet session may still be open): %w", loginPrompt, err)
	}
	if err := s.writeLine(user); err != nil {
		return fmt.Errorf("ont: send username: %w", err)
	}
	if _, _, err := s.readUntil(passPrompt); err != nil {
		return fmt.Errorf("ont: no %s prompt: %w", passPrompt, err)
	}
	if err := s.writeLine(pass); err != nil {
		return fmt.Errorf("ont: send password: %w", err)
	}
	_, which, err := s.readUntil(prompt, loginPrompt, passPrompt)
	if err != nil {
		return fmt.Errorf("ont: no %s prompt after login: %w", prompt, err)
	}
	if which != 0 {
		return ErrAuth
	}
	s.authed = true
	return nil
}

// Run sends one allowlisted command and returns its cleaned output: no
// command echo, no "success!" line, no prompt, "\n" line endings.
func (s *Session) Run(cmd string) (string, error) {
	if !IsReadCommand(cmd) {
		return "", fmt.Errorf("%w: %q", ErrNotAllowed, cmd)
	}
	if err := s.writeLine(cmd); err != nil {
		return "", fmt.Errorf("ont: send %q: %w", cmd, err)
	}
	raw, _, err := s.readUntil(prompt)
	if err != nil {
		return "", fmt.Errorf("ont: %q: %w", cmd, err)
	}
	return cleanOutput(cmd, raw)
}

// Close frees the session slot. After a successful login it sends "quit",
// half-closes, drains until the ONT hangs up (bounded by quitTimeout) and
// closes; draining first avoids a TCP reset that could drop the quit. Before
// login it only closes the socket: at a Login: or Password: prompt "quit"
// would count as one more failed login attempt. Safe to call more than once.
func (s *Session) Close() error {
	var err error
	s.closeOnce.Do(func() {
		s.stop()
		s.mu.Lock()
		s.closing = true
		_ = s.conn.SetDeadline(time.Now().Add(quitTimeout))
		s.mu.Unlock()
		if !s.authed {
			err = s.conn.Close()
			return
		}
		if _, werr := s.conn.Write([]byte("quit\r\n")); werr == nil {
			if tc, ok := s.conn.(*net.TCPConn); ok {
				_ = tc.CloseWrite()
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(s.r, maxReplySize))
		}
		err = s.conn.Close()
	})
	return err
}

// readUntil reads data bytes until the buffer ends with one of markers and
// returns the buffer and the index of the marker that matched.
func (s *Session) readUntil(markers ...string) (string, int, error) {
	if err := s.ctx.Err(); err != nil {
		return "", -1, err
	}
	deadline := time.Now().Add(s.ioTimeout)
	ctxBound := false
	if d, ok := s.ctx.Deadline(); ok && d.Before(deadline) {
		deadline, ctxBound = d, true
	}
	if err := s.conn.SetReadDeadline(deadline); err != nil {
		return "", -1, err
	}
	var buf []byte
	for {
		b, err := s.readData()
		if err != nil {
			var ne net.Error
			switch cerr := s.ctx.Err(); {
			case cerr != nil:
				err = cerr
			case ctxBound && errors.As(err, &ne) && ne.Timeout():
				// The socket deadline was the context deadline and can fire a
				// moment before the context reports it.
				err = context.DeadlineExceeded
			}
			return "", -1, err
		}
		buf = append(buf, b)
		if len(buf) > maxReplySize {
			return "", -1, ErrReplyTooLarge
		}
		for i, m := range markers {
			if bytes.HasSuffix(buf, []byte(m)) {
				return string(buf), i, nil
			}
		}
	}
}

// readData returns the next data byte, answering option negotiation on the
// way: every DO gets WONT and every WILL gets DONT, once per option, so the
// connection stays a plain NVT. Subnegotiations are skipped.
func (s *Session) readData() (byte, error) {
	for {
		b, err := s.r.ReadByte()
		if err != nil || b != telnetIAC {
			return b, err
		}
		cmd, err := s.r.ReadByte()
		if err != nil {
			return 0, err
		}
		switch cmd {
		case telnetIAC:
			return telnetIAC, nil // escaped 0xFF data byte
		case telnetDO, telnetDONT, telnetWILL, telnetWONT:
			opt, err := s.r.ReadByte()
			if err != nil {
				return 0, err
			}
			if err := s.refuse(cmd, opt); err != nil {
				return 0, err
			}
		case telnetSB:
			if err := s.skipSubnegotiation(); err != nil {
				return 0, err
			}
		}
		// NOP, GA and other two-byte commands carry no data.
	}
}

func (s *Session) refuse(cmd, opt byte) error {
	var reply byte
	switch cmd {
	case telnetDO:
		reply = telnetWONT
	case telnetWILL:
		reply = telnetDONT
	default:
		return nil // DONT and WONT need no answer
	}
	key := [2]byte{cmd, opt}
	if s.refused[key] {
		return nil
	}
	s.refused[key] = true
	return s.write([]byte{telnetIAC, reply, opt})
}

func (s *Session) skipSubnegotiation() error {
	for n := 0; n < maxReplySize; n++ {
		b, err := s.r.ReadByte()
		if err != nil {
			return err
		}
		if b != telnetIAC {
			continue
		}
		next, err := s.r.ReadByte()
		if err != nil {
			return err
		}
		if next == telnetSE {
			return nil
		}
	}
	return ErrReplyTooLarge
}

func (s *Session) writeLine(line string) error { return s.write([]byte(line + "\r\n")) }

func (s *Session) write(p []byte) error {
	if err := s.conn.SetWriteDeadline(time.Now().Add(s.ioTimeout)); err != nil {
		return err
	}
	_, err := s.conn.Write(p)
	return err
}

var ansiEscape = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)

// cleanOutput turns "cmd\r\n<body>\r\n\r\nsuccess!\r\nWAP>" into "<body>".
// An "ERROR::..." line becomes a *CommandError.
func cleanOutput(cmd, raw string) (string, error) {
	raw = strings.TrimSuffix(raw, prompt)
	raw = ansiEscape.ReplaceAllString(raw, "")
	raw = strings.NewReplacer("\r", "", "\x00", "").Replace(raw)
	lines := strings.Split(raw, "\n")
	for len(lines) > 0 && strings.TrimSpace(lines[0]) == "" {
		lines = lines[1:]
	}
	if len(lines) > 0 && strings.TrimSpace(lines[0]) == cmd {
		lines = lines[1:]
	}
	for _, l := range lines {
		if msg, ok := strings.CutPrefix(strings.TrimSpace(l), "ERROR::"); ok {
			return "", &CommandError{Command: cmd, Message: strings.TrimSpace(msg)}
		}
	}
	for len(lines) > 0 {
		last := strings.TrimSpace(lines[len(lines)-1])
		if last != "" && last != "success!" {
			break
		}
		lines = lines[:len(lines)-1]
	}
	return strings.Join(lines, "\n"), nil
}
