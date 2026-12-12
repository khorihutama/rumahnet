package ont

// Read-only commands verified on HG8245W5-6T SW V5R020C10S246. These are the
// only commands Session.Run will send. "display current-configuration",
// "display sn" and "display specsn" are deliberately absent: their output
// holds credentials or serial numbers.
const (
	CmdVersion    = "display version"
	CmdDeviceInfo = "display deviceInfo"
	CmdOptic      = "display optic"
	CmdBoardTemps = "display board-temperatures"
	CmdWANDetail  = "display waninfo all detail"
	CmdPONStats   = "display pon statistics"
)

var readCommands = [...]string{
	CmdVersion,
	CmdDeviceInfo,
	CmdOptic,
	CmdBoardTemps,
	CmdWANDetail,
	CmdPONStats,
}

// IsReadCommand reports whether cmd is on the read-only allowlist.
func IsReadCommand(cmd string) bool {
	for _, c := range readCommands {
		if c == cmd {
			return true
		}
	}
	return false
}

// ReadCommands returns a copy of the allowlist.
func ReadCommands() []string { return append([]string(nil), readCommands[:]...) }
