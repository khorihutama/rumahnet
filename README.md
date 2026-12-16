# RumahNet Command Center

A small Go service for a home network node. It reads telemetry from a Huawei HG8245W5-6T ONT over local Telnet, keeps samples and monthly data usage in SQLite, alerts a Telegram chat when something changes, and serves a local web dashboard. It is built for an HG680P set-top box running Armbian (ARM64, 2 GB RAM) and ships as one static binary.

## What it does

- **Read-only ONT collector.** One short Telnet session per poll. It logs in, runs six `display` commands, sends `quit` and closes. The ONT allows a single Telnet session, so the slot is always freed, including on timeouts and errors. If the login never succeeds, the socket is closed without `quit`, because at a `Login:` prompt `quit` would count as one more failed login.

  | Command | Fields kept |
  |---|---|
  | `display version` | hardware, main/standby software, uboot |
  | `display deviceInfo` | model, uptime (serial fields are dropped) |
  | `display optic` | link status, RxPower/TxPower dBm, bias mA, voltage mV, module °C |
  | `display board-temperatures` | optical, SoC, Wi-Fi °C |
  | `display waninfo all detail` | INTERNET interface: status, VLAN, IPv4, address class, whether an IPv6 prefix is assigned (not the prefix itself), MTU |
  | `display pon statistics` | cumulative Rx/Tx octets and packets, dropped packets |

- **Host timestamps.** Every reading is stamped with the collector's clock. The ONT clock is not used because its NTP is not running.
- **SQLite storage** (`DB_PATH`, pure Go driver, no cgo):
  - `samples`: one row per poll with RxPower/TxPower, optical/SoC/Wi-Fi temperature, uptime, link state, CGNAT flag, IPv4 class, PON byte counters, poll duration and an outcome (`ok`, `partial`, `auth`, `timeout`, `unreachable`). Rows older than `SAMPLE_RETENTION_DAYS` (default 30) are deleted hourly.
  - `monthly_traffic`: download and upload per calendar month in the host time zone, plus the last raw counters, the last uptime, and how many ONT reboots and 32-bit wraps were corrected.
  - WAL journal, `synchronous=NORMAL`, `busy_timeout=5s`, one connection, a 2 MiB page cache.
- **Monthly data usage** from the cumulative PON counters, which survive neither an ONT reboot nor a 32-bit rollover:

  | Case | How the delta is counted |
  |---|---|
  | Counters went up | `current - previous` |
  | Uptime went down (ONT rebooted) | `current` (the counters restarted from zero) |
  | A counter went down, uptime went up, previous below 2^32 | `2^32 - previous + current` (32-bit wrap) |
  | A counter went down while the ONT was rebooted during a collector stop longer than the old uptime | `current` (detected from the ONT boot time moving forward by more than 10 minutes) |
  | A counter at or above 2^32 went down | `current` (never negative, never a fake jump) |

  The newest month row carries the baseline, so a restarted collector continues where it stopped and counts the traffic of the downtime. A new month starts a new row and the previous month stays archived untouched. A reading without uptime is skipped, and the next complete one counts everything since the last baseline.
- **Average speed** from the same counters: the byte delta between the last two good polls, times 8, divided by the seconds between them. With the default `POLL_INTERVAL=60s` it is a one-minute average, not a live speedometer, and the dashboard labels it that way. The same delta rules apply (32-bit wrap counted, reboot not). Instead of a wrong number the speed is shown as `—` with the reason in `throughput_unavailable`:

  | Reason | When |
  |---|---|
  | `first_sample` | only one good poll since the collector started |
  | `rebooted` | the ONT restarted between the two polls |
  | `counter_anomaly` | a counter at or above 2^32 went down |
  | `clock` | no time passed between the polls, or the host clock went back |
  | `gap` | the polls are more than 15 minutes apart |
  | `implausible` | the result is above 2.5 Gbps, the GPON downstream rate |
  | `no_sample` | the last poll failed or had no traffic counters |
- **Dashboard** (`HTTP_BIND`, default `127.0.0.1:8080`): one page served from the binary, with no CDN or external file, so it works offline on the LAN and on a 390 px phone screen.
  - Line state first: normal, needs checking (RxPower out of range, link not `ok`, too hot, sections that failed), stale, ONT unreachable or login rejected. Values from an old or failed poll are dimmed and labelled with their time; they are never shown as fresh.
  - Optical signal, temperatures and Wi-Fi radios with the alert limits drawn as a range ruler.
  - WAN status, WAN IPv4 alongside its CGNAT/public address class (also summarized in the status banner), ONT model, firmware and uptime.
  - Average download and upload speed over the last poll interval, or `—` with the reason.
  - Download, upload and total for the current month, the corrections applied, and a table of earlier months.
  - 24-hour and 7-day SVG trends for RxPower and SoC/optical temperature.
  - A live clock in the header, kept apart from the time of the last ONT reading.
  - Refreshes every 30 seconds from the JSON API (`/api/status`, `/api/traffic`, `/api/history?range=24h|7d`). Light and dark follow the device setting. `/api/status` carries the speed as `throughput_rx_bps`, `throughput_tx_bps` and `throughput_window_sec`, and a failed poll as `last_error_kind` (`auth`, `timeout`, `unreachable` or `no_data`); the error text itself stays in the log.
  - `GET /healthz` is public and returns only `{"status": "..."}`: `200` with `ok`, otherwise `503` with `starting`, `auth_failed`, `ont_unreachable` or `stale`.
- **Telegram alerts** for:
  - ONT unreachable (after `ALERT_FAIL_AFTER` failed polls), and recovery
  - ONT rejected the login, sent once with no reminders, and recovery
  - ONT reboot (uptime went down)
  - WAN IPv4 change, showing the previous and current WAN IPv4 addresses together with their class: CGNAT (RFC 1918 or RFC 6598) or public
  - RxPower outside `RX_POWER_MIN_DBM`..`RX_POWER_MAX_DBM`
  - optical link not `ok`
  - SoC or optical temperature at or above its limit

  Problems alert once, repeat every `ALERT_REMIND_INTERVAL` while unresolved, and send a recovery when they clear. `ALERT_COOLDOWN` suppresses flapping. Alerts and bot replies use Telegram's HTML parse mode: the first line is a status badge (🔴 problem, 🟡 warning, 🟢 recovered, 🔵 information, 🧪 test) and a bold title, so a lock-screen preview says what happened; values are monospace and the time is in italics. Every value is HTML-escaped, and a message that is not valid Telegram HTML is refused before it is sent. The client dials IPv4 first and falls back to IPv6, because the HG680P resolves AAAA records for `api.telegram.org` without having a public IPv6 route.
- **Telegram bot** (on by default when `TELEGRAM_BOT_TOKEN` and a numeric `TELEGRAM_CHAT_ID` are set; `TELEGRAM_BOT_ENABLED=false` turns it off and keeps the alerts):

  | Command | Reply |
  |---|---|
  | `/start`, `/help` | the command list, with buttons for the four commands below |
  | `/status` | line state, RxPower, temperatures, WAN status, WAN IPv4 and class, ONT uptime and the average speed |
  | `/traffic` | data usage this month, the corrections applied and the last archived months |
  | `/history` | the last 24 hours: sample count, RxPower and temperature range, average and peak speed |
  | `/health` | collector state, last poll and error kind, version, process uptime, SQLite check |

  - Long polling (`getUpdates`) over the same IPv4-first client, so no webhook and no open inbound port.
  - Answers only the chat in `TELEGRAM_CHAT_ID`. Messages from other chats get no reply and are logged with the chat id and type only, never the text.
  - At startup it registers the `/` command menu with `setMyCommands`, scoped to the `TELEGRAM_CHAT_ID` chat only, so other chats do not see the list. It sends no message. If Telegram cannot be reached yet, polling starts anyway and the menu is registered after a later successful poll, spaced like the retry backoff below.
  - Read-only: replies come from the latest poll in memory and from SQLite. The bot never opens a Telnet session.
  - At most 6 replies in a burst, then one every 2 seconds. Commands older than 2 minutes (sent while the service was down) are skipped.
  - After a failed request it waits 2 seconds, doubling up to 5 minutes, and follows Telegram's `retry_after`. It stops with the daemon on `SIGINT`/`SIGTERM`.

## IPv4 address classes

| `ipv4_class` | Range | `behind_cgnat` |
|---|---|---|
| `rfc1918` | `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16` | `true` |
| `rfc6598` | `100.64.0.0/10` (shared address space for CGNAT) | `true` |
| `public` | any other routable unicast address | `false` |
| `other` | loopback, link-local, multicast, `0.0.0.0/8`, `192.0.0.0/24`, `198.18.0.0/15`, `240.0.0.0/4` | `false` |
| `none` | no IPv4 on the interface | `false` |

## Security model

- **Read-only commands only.** `Session.Run` refuses any command outside the six-entry allowlist. A test parses every non-test source file and fails if a string literal starts with a write verb (`set`, `save`, `reboot`, `reset`, `restore`, `delete`, ...). The only exception is the exact SQLite retention statement `DELETE FROM samples WHERE ts < ?`, listed by its full text.
- **No device identifiers stored.** Parsers copy whitelisted fields only. Serial numbers, the WAN MAC address, the IPv6 prefix and interface identifiers, ONT management addresses, raw error texts and credentials never enter the API or a Telegram message. The SQLite database also leaves out the WAN IPv4 address (storing the address class only); the live WAN IPv4 from the ONT is shown in the dashboard, `/status`, and WAN IPv4 change alerts alongside its address class.
- **Dashboard login.**
  - Any `HTTP_BIND` other than loopback refuses to start until `DASHBOARD_USER` and `DASHBOARD_PASSWORD` are set. When they are set, the login applies on loopback as well.
  - The password needs at least 8 characters; control characters and invalid UTF-8 are refused.
  - Credentials are compared in constant time on their SHA-256. Sessions are 32 random bytes from `crypto/rand`, kept in memory as hashes, valid for 24 hours, and dropped on logout or restart.
  - The session cookie is `HttpOnly`, `SameSite=Lax`, `Path=/`. `Secure` is set only when the request arrives over TLS: on plain HTTP in the LAN the browser would not send a `Secure` cookie at all.
  - Five failed logins from one client block that client for 5 minutes (`429` with `Retry-After`), even with the right password. A client is one IPv4 address or one IPv6 `/64`, because an IPv6 host can pick any address in its `/64`.
  - Thirty failed logins in 5 minutes from all clients together block every login until the window ends, so rotating addresses does not buy more guesses. The per-client table is capped at 4096 entries.
  - `POST /login` and `POST /logout` need a double-submit CSRF token in a `SameSite=Strict` cookie that must equal the form field. The token is 32 random bytes plus an HMAC-SHA256 over them with a key made fresh at every start, checked in constant time, so a cookie planted from another host or kept from before a restart is refused. They are the only routes that accept a method other than `GET`/`HEAD`.
  - Cross-origin POSTs are refused (`403`, logged with method, path, `Sec-Fetch-Site`, `Origin` and `Host`, never cookies). `Sec-Fetch-Site` other than `same-origin` or `none` is refused, and so is an `Origin` that is not `http://` plus the `Host` header (`https://` over TLS) or a `TRUSTED_ORIGINS` entry. On plain HTTP to a LAN or Tailscale address browsers send no `Sec-Fetch-Site`, and some send `Origin: null`; such a POST goes on to the CSRF token check instead of being refused. Go's `http.CrossOriginProtection` is not used, because it refuses that same-origin login.
  - `TRUSTED_ORIGINS` (optional, comma-separated `scheme://host[:port]`) lists extra origins for a reverse proxy, for example `https://rumahnet.example`. Opening the dashboard by its own address needs no entry. Host names must be ASCII; write an internationalized name in its `xn--` form, as browsers send it.
  - Requests whose `Host` header is not the dashboard's are refused with `421`, against DNS rebinding. Loopback, `localhost`, private addresses (RFC 1918 and IPv6 ULA) and `100.64.0.0/10` (Tailscale) pass, so the LAN and Tailscale addresses work without setup. A host name passes only when it is in `ALLOWED_HOSTS` (comma-separated, exact match, no port) or is the host of a `TRUSTED_ORIGINS` entry.
  - Rejected requests are logged at most 20 times a minute, then one line says how many were dropped.
  - Without a session, pages redirect to `/login` (`302`) and `/api/*` answers `401`.
  - Every response carries `Content-Security-Policy: default-src 'none'; script-src 'self'; style-src 'self'; ...` (no inline script or style), `X-Frame-Options: DENY`, `X-Content-Type-Options: nosniff` and `Referrer-Policy: same-origin` (other sites get no `Referer`; `no-referrer` would also turn the dashboard's own form `Origin` into `null`).
- **Plain HTTP stays inside the LAN.** The dashboard has no TLS. Reach it from the LAN or over Tailscale; never forward the port to the internet.
- **IPv4 listener by default.** `HTTP_BIND=0.0.0.0:8080` (or any IPv4 address, a host name or an empty host) opens an IPv4-only socket, so a global IPv6 address on the device does not expose the dashboard. Only an explicit IPv6 host such as `[::1]:8080` listens on IPv6.
- **Secrets stay in `.env`.**
  - Credentials live only in `.env` (ignored by Git) or the environment.
  - On Linux the service refuses to load an `.env` that group or others can access. `0600` and `0400` are accepted.
  - The database folder is created with `0700`; the database file and its WAL/SHM files are kept at `0600`.
  - Config errors name the variable or line number, never the value.
- **Strict credential and token formats.**
  - `ONT_USERNAME` and `ONT_PASSWORD` are rejected if they contain control characters (CR, LF, NUL, ...), DEL or byte `0xFF` (Telnet IAC). They are checked again before anything is sent over Telnet.
  - `TELEGRAM_BOT_TOKEN` must match `<digits>:<letters, digits, _ or ->`.
  - The token, including its URL-escaped and quoted forms, is removed from any HTTP error before it is logged.
- **Login backoff.** When the ONT rejects the credentials, login attempts pause for 5 minutes, then 10, 20 and so on, up to 6 hours between tries. A wrong password then costs about ten attempts a day instead of one per poll, which keeps the ONT account from locking. One Telegram alert is sent. Polling resumes normally after the next successful login.
- **Telnet stays on the LAN.** Telnet is unencrypted, so keep the ONT's WAN-side Telnet disabled and run the collector only from the trusted LAN.

## Configure

```sh
cp .env.example .env
chmod 600 .env
$EDITOR .env        # ONT_USERNAME, ONT_PASSWORD, DASHBOARD_USER, DASHBOARD_PASSWORD, optionally TELEGRAM_* and ALLOWED_HOSTS
```

All settings with defaults are listed in [`.env.example`](.env.example). Environment variables override the file.

## Build

```sh
git clone https://github.com/khorihutama/rumahnet.git && cd rumahnet
```

Requires Go 1.26 or newer. `go.mod` pins `toolchain go1.26.12`, so the `go` command fetches that patched toolchain automatically (`GOTOOLCHAIN=auto`). Release binaries must be built with it.

```sh
go test ./...
go vet ./...

# ARM64 binary for the HG680P; the version string is what --version prints
VERSION=$(git describe --always --dirty)
GOOS=linux GOARCH=arm64 GOARM64=v8.0 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=$VERSION" -o dist/rumahnet-linux-arm64 ./cmd/rumahnet
sha256sum dist/rumahnet-linux-arm64
```

On Windows PowerShell:

```powershell
$version = git describe --always --dirty
$env:GOOS="linux"; $env:GOARCH="arm64"; $env:GOARM64="v8.0"; $env:CGO_ENABLED="0"
go build -trimpath -ldflags "-s -w -X main.version=$version" -o dist/rumahnet-linux-arm64 ./cmd/rumahnet
```

The same source, toolchain and version string give the same SHA-256, so a build can be checked against a release binary.

## Run

```sh
./rumahnet --once         # one poll, sanitized JSON on stdout; exit 0 only if every command succeeded
./rumahnet --test-alert   # one test message to the configured Telegram chat
./rumahnet                # daemon: poll every POLL_INTERVAL, store, alert, serve the dashboard
./rumahnet --env /path/to/.env
```

`--once` and `--test-alert` do not open the database. The daemon stops cleanly on `SIGINT`/`SIGTERM` and checkpoints the WAL on exit.

## Deploy on the HG680P

```sh
install -d -m 700 /home/armbian/rumahnet /home/armbian/rumahnet/data
# copy dist/rumahnet-linux-arm64 to /home/armbian/rumahnet/rumahnet and .env next to it, then:
chmod 700 /home/armbian/rumahnet/rumahnet
chmod 600 /home/armbian/rumahnet/.env
sudo install -m 644 deploy/rumahnet.service /etc/systemd/system/rumahnet.service
sudo systemctl daemon-reload && sudo systemctl enable --now rumahnet
journalctl -u rumahnet -f
curl -s http://127.0.0.1:8080/healthz
```

The unit runs as `armbian` with a read-only filesystem view except `/home/armbian/rumahnet/data`, no capabilities, `GOMEMLIMIT=48MiB` and `MemoryMax=96M`. The data folder must exist before the first start because the rest of the home directory is read-only to the service.

## Resource use

Measured on loopback against the fake ONT with 30 days of one-minute samples in the database (the full default retention), dashboard requests every few seconds and a 10 s poll interval:

| Measure | Value |
|---|---|
| Binary, `linux/arm64` | about 12.4 MiB |
| Peak RSS, native `linux/amd64` | about 21.7 MiB |
| Peak RSS, `linux/arm64` under `qemu-aarch64-static` | about 66.7 MiB, including the emulator itself |
| Database after 30 days of samples (checkpointed) | about 3.5 MiB |

These numbers come from a development machine, not from the HG680P. Check `systemctl --user status rumahnet` after deploying and adjust `GOMEMLIMIT` and `MemoryMax` if the real peak differs.

## Tests

`go test ./...` runs without network access or hardware:

- **Parsers** are checked against sanitized captures from the real ONT in [`internal/ont/onttest/testdata`](internal/ont/onttest/testdata).
- **A fake Telnet server** covers option negotiation, the login flow, wrong passwords, a busy session slot, hung commands, `quit` on every exit path and context cancellation.
- **The store** simulates normal growth, an ONT reboot, a reboot during a long collector stop, a 32-bit wrap at the live counter values, a collector restart that reopens the file, a month change at midnight with the archive left untouched, a host clock going back, retention pruning and file permissions. The average speed is checked for normal traffic, an idle line, a 32-bit wrap, a reboot, a single sample, polls at the same time or too far apart and implausible values.
- **The dashboard** is tested for login, wrong passwords, CSRF, cross-origin rejection (`Sec-Fetch-Site`, foreign `Origin`, other port or scheme, `TRUSTED_ORIGINS`) and same-origin login on plain HTTP to a LAN address with or without `Origin: null`, rate limiting (per address, per IPv6 `/64`, global, and a bounded table under 6,000 rotating addresses), session expiry, logout, `302`/`401` without a session, security headers, no inline code in the templates, no directory listing under `/assets/`, an IPv4-only socket for `0.0.0.0`, `421` for a foreign `Host`, CSRF tokens signed by another process, the capped rejection log, an `/api/status` without the IPv6 prefix or error text, the live clock and speed panel, and the traffic and history API.
- **The alert engine** is tested for reboot, IP change, thresholds, cooldown, reminders and recovery.
- **The Telegram client** runs against an `httptest` server, including token redaction, timeouts and the IPv4-first dialer.
- **The bot** is tested for every command and button, silence towards other chats, stale and failing states, the rate limit, skipped old commands, backoff, `retry_after` and stopping during a wait.
- **End-to-end runs** cover `--once`, `--test-alert`, daemon mode with the dashboard login and the bot, persistence of every poll, the average speed, and refusing a network bind without dashboard credentials.

## Limitations

- **No per-WAN or per-device traffic.** The PON counters are aggregate GPON traffic for the whole line.
- **Usage between the last poll and an ONT reboot is lost.** The counters restart from zero, so traffic after the last reading before the reboot cannot be recovered.
- **Downtime across a month boundary** is counted in the month of the first reading after the collector comes back.
- **Sessions do not survive a restart.** Restarting the service signs everyone out.
- **Fixed Telnet prompts.** The login flow and output formats match firmware `V5R020C10S246`. Other firmware may use different prompts.
- **Failed alerts are not retried.** An alert that Telegram rejects is logged and dropped.
- **Speed is an average.** It covers one poll interval of aggregate GPON traffic, so short bursts are smoothed out.

## License

MIT. See [LICENSE](LICENSE).
