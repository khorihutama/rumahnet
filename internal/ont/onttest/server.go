// Package onttest is a fake HG8245W5-6T Telnet server for tests. It replays
// the sanitized captures in testdata with the login flow, option negotiation
// and framing observed on the real device.
package onttest

import (
	"bufio"
	"embed"
	"net"
	"strings"
	"sync"
	"testing"
)

//go:embed testdata/*.txt
var fixtures embed.FS

// Fixture returns a capture by file name, for example "optic.txt".
func Fixture(name string) string {
	b, err := fixtures.ReadFile("testdata/" + name)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// DefaultResponses maps each read command to its capture.
func DefaultResponses() map[string]string {
	return map[string]string{
		"display version":            Fixture("version.txt"),
		"display deviceInfo":         Fixture("deviceinfo.txt"),
		"display optic":              Fixture("optic.txt"),
		"display board-temperatures": Fixture("board-temperatures.txt"),
		"display waninfo all detail": Fixture("waninfo-detail.txt"),
		"display pon statistics":     Fixture("pon-statistics.txt"),
	}
}

// Negotiation is what the server offers on connect: WILL ECHO, WILL SGA,
// DO TTYPE, DO NAWS, plus a subnegotiation the client must skip.
var Negotiation = []byte{
	255, 251, 1, // IAC WILL ECHO
	255, 251, 3, // IAC WILL SUPPRESS-GO-AHEAD
	255, 253, 24, // IAC DO TERMINAL-TYPE
	255, 253, 31, // IAC DO NAWS
	255, 250, 24, 1, 255, 240, // IAC SB TERMINAL-TYPE SEND IAC SE
}

// Server is a single-session fake ONT.
type Server struct {
	Addr string

	// Configure through Start options only.
	User, Pass string
	Responses  map[string]string // command -> capture (LF or CRLF)
	Hang       map[string]bool   // commands that never get a reply
	NoLogin    bool              // never show Login: (session slot busy)
	HangUp     bool              // close right after accepting

	ln net.Listener
	wg sync.WaitGroup

	mu       sync.Mutex
	commands []string  // lines received after login, including "quit"
	replies  [][3]byte // IAC triples received from the client
	sessions int
	attempts int      // usernames received
	preAuth  []string // lines received at Login: after a busy slot or failed login
}

// Start listens on a loopback port and stops when the test ends. Options
// adjust the configuration before the server goroutine starts; changing the
// exported fields afterwards is a data race.
func Start(t testing.TB, opts ...func(*Server)) *Server {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{
		Addr:      ln.Addr().String(),
		User:      "test-user",
		Pass:      "test-pass",
		Responses: DefaultResponses(),
		Hang:      map[string]bool{},
		ln:        ln,
	}
	for _, o := range opts {
		o(s)
	}
	s.wg.Add(1)
	go s.serve()
	t.Cleanup(s.Close)
	return s
}

// Close stops the listener and waits for the session goroutine.
func (s *Server) Close() {
	_ = s.ln.Close()
	s.wg.Wait()
}

// Commands returns the lines the client sent after a successful login.
func (s *Server) Commands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.commands...)
}

// Replies returns the IAC negotiation triples the client sent.
func (s *Server) Replies() [][3]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][3]byte(nil), s.replies...)
}

// Sessions returns how many connections were accepted.
func (s *Server) Sessions() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions
}

// LoginAttempts returns how many usernames were received at a Login: prompt.
func (s *Server) LoginAttempts() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.attempts
}

// UnauthenticatedLines returns lines received at a Login: prompt that the
// client left without logging in (for example a stray "quit").
func (s *Server) UnauthenticatedLines() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.preAuth...)
}

// holdUnauthenticated records anything the client sends until it hangs up.
func (s *Server) holdUnauthenticated(r *bufio.Reader) {
	for {
		line, err := s.readLine(r)
		if err != nil {
			return
		}
		s.mu.Lock()
		s.preAuth = append(s.preAuth, line)
		s.mu.Unlock()
	}
}

func (s *Server) serve() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.sessions++
		s.mu.Unlock()
		s.handle(conn) // one session at a time, like the real ONT
	}
}

func (s *Server) handle(conn net.Conn) {
	defer conn.Close()
	if s.HangUp {
		return
	}
	r := bufio.NewReader(conn)
	write := func(str string) { _, _ = conn.Write([]byte(str)) }

	_, _ = conn.Write(Negotiation)
	if s.NoLogin {
		write("\r\nWelcome Visiting Huawei Home Gateway\r\n")
		s.holdUnauthenticated(r) // hold the slot until the client gives up
		return
	}
	write("\r\nWelcome Visiting Huawei Home Gateway\r\nCopyright by Huawei Technologies Co., Ltd.\r\n\r\nLogin:")
	user, err := s.readLine(r)
	if err != nil {
		return
	}
	s.mu.Lock()
	s.attempts++
	s.mu.Unlock()
	write(user + "\r\nPassword:") // the ONT echoes the username, not the password
	pass, err := s.readLine(r)
	if err != nil {
		return
	}
	if user != s.User || pass != s.Pass {
		// The real failure text was not captured; the client only relies on
		// Login: being shown again.
		write("\r\nUsername or password error!\r\nLogin:")
		s.holdUnauthenticated(r)
		return
	}
	write("\r\nPassword is default value, please modify it!\r\nWAP>")

	for {
		line, err := s.readLine(r)
		if err != nil {
			return
		}
		s.mu.Lock()
		s.commands = append(s.commands, line)
		s.mu.Unlock()
		switch {
		case line == "quit":
			return
		case s.Hang[line]:
			continue
		}
		body, ok := s.Responses[line]
		if !ok {
			write(line + "\r\nERROR::Command is not existed\r\n\r\nWAP>")
			continue
		}
		body = strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\n", "\r\n")
		if !strings.HasPrefix(body, line+"\r\n") {
			body = line + "\r\n" + body
		}
		if !strings.HasSuffix(body, "\r\n") {
			body += "\r\n"
		}
		write(body + "WAP>")
	}
}

// readLine reads one CRLF line, recording and stripping IAC triples.
func (s *Server) readLine(r *bufio.Reader) (string, error) {
	var b strings.Builder
	for {
		c, err := r.ReadByte()
		if err != nil {
			return "", err
		}
		if c == 255 {
			cmd, err1 := r.ReadByte()
			opt, err2 := r.ReadByte()
			if err1 != nil || err2 != nil {
				return "", net.ErrClosed
			}
			s.mu.Lock()
			s.replies = append(s.replies, [3]byte{255, cmd, opt})
			s.mu.Unlock()
			continue
		}
		if c == '\n' {
			return strings.TrimSuffix(b.String(), "\r"), nil
		}
		b.WriteByte(c)
	}
}
