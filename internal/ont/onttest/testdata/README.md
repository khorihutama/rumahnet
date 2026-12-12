# ONT fixtures

Captured from a Huawei HG8245W5-6T (SW `V5R020C10S246`) over local Telnet with read-only `display` commands. Serial numbers and MAC addresses were replaced with placeholders before the files were saved; column layout, padding and trailing spaces are as captured.

| File | Command | Source |
|---|---|---|
| `version.txt` | `display version` | captured (includes the command echo) |
| `deviceinfo.txt` | `display deviceInfo` | captured |
| `optic.txt` | `display optic` | captured |
| `board-temperatures.txt` | `display board-temperatures` | captured |
| `waninfo-detail.txt` | `display waninfo all detail` | captured, INTERNET block only |
| `pon-statistics.txt` | `display pon statistics` | captured (no `success!` line in the capture) |
| `waninfo-detail-3wan.txt` | `display waninfo all detail` | **reconstructed**: the VOIP and IPTV blocks follow the captured block format with the VLAN/IP/binding values noted in the capture report |

Do not add real serial numbers, MAC addresses or credentials here.
