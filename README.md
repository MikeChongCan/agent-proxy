# agentproxy

A single Go daemon that **owns the PTYs** of your terminal and coding-agent CLIs
(Claude Code, Codex, Amp, plain shells…). Every frontend attaches to the same live
session as an equal client and can type into it:

```
                     ┌──────────────────────────── agentproxy serve ───────────────────────────┐
  claude / codex ◄──►│ PTY + 4 MB scrollback ring + status (output activity / OSC 7501)        │
                     │                                                                          │
                     │  unix socket ~/.agentproxy/agentproxy.sock   (CLI, herdr panes, hc)      │
                     │  http://127.0.0.1:7777  + bearer token        (Rex, browsers, scripts)   │
                     │  outbound ws:// uplink → Rex                  (optional)                 │
                     └───────▲───────────────────▲───────────────────────▲─────────────────────┘
                             │                   │                       │
                herdr pane:  │      hc terminal: │              Rex: HTTP/WS API or
        `agentproxy attach X`│ `agentproxy attach X`            the uplink protocol
```

* Pure Go standard library — no third-party modules (own PTY + WebSocket code).
* Linux, macOS and Windows 10 1809+ (arm64/amd64). Requires Go 1.22+ to build.
* Sessions survive every client: close herdr, restart Rex, the agent keeps running.

## Install

```sh
curl -fsSL https://raw.githubusercontent.com/MikeChongCan/agent-proxy/main/install.sh | sh
agentproxy serve --daemon --mirror hc,rex   # or: agentproxy serve (foreground, logs to stderr)
```

The script gets the right binary for macOS or Linux (arm64, amd64) from
[GitHub Releases](https://github.com/MikeChongCan/agent-proxy/releases), checks its
SHA-256 and puts it in `~/.local/bin`. Set `AGENTPROXY_INSTALL_DIR` for another folder or
`AGENTPROXY_VERSION=v0.2.0` for a fixed version. herdr's resume command needs
`agentproxy` on your `PATH`.

Windows (PowerShell):

```powershell
irm https://raw.githubusercontent.com/MikeChongCan/agent-proxy/main/install.ps1 | iex
agentproxy serve --daemon --mirror hc
```

See [Windows](#windows) for details.

From source (Go 1.22+):

```sh
git clone https://github.com/MikeChongCan/agent-proxy && cd agent-proxy
go build -o ~/.local/bin/agentproxy .
```

Logs (daemon mode): `~/.agentproxy/agentproxy.log`. Token: `agentproxy token`.

### Agent skill

`skills/agentproxy/SKILL.md` teaches a coding agent (Claude Code and others) to use
agentproxy. Install it for Claude Code:

```sh
mkdir -p ~/.claude/skills && cp -R skills/agentproxy ~/.claude/skills/
```

### Release

Push a tag like `v0.2.0`. The `release` workflow runs the tests, builds the macOS and Linux
`.tar.gz` and Windows `.zip` files (arm64, amd64) and publishes them with `checksums.txt`
on GitHub Releases.

## Everyday use

```sh
agentproxy run -- claude                     # start + attach here (Ctrl-\ detaches, agent keeps running)
agentproxy spawn --name rev -- codex         # start in background
agentproxy ls
agentproxy attach rev                        # from any terminal, herdr pane or hc terminal
agentproxy send rev --submit "review the diff in src/"
agentproxy wait rev --until idle --timeout 15m
agentproxy text rev --lines 40               # plain-text tail (ANSI stripped)
agentproxy send rev --keys esc               # keys: enter esc tab up down ctrl+c shift+tab …
agentproxy kill rev ; agentproxy rm rev
```

## herdr (TUI / desktop) integration

**Plugin** (`herdr-plugin/`):

```sh
herdr plugin link /path/to/agentproxy/herdr-plugin     # dev
# or push it to GitHub with the topic `herdr-plugin` and: herdr plugin install you/agentproxy/herdr-plugin
```

* `[[startup]]` starts the daemon with `--mirror herdr`, so **any session Rex starts appears
  as a new herdr tab automatically**.
* Actions: *new Claude Code session*, *new Codex session*, *new shared shell* (bind with
  `[[keys.command]] type = "plugin_action" command = "agentproxy.new-claude"`).
* Popup pane `sessions`: `herdr plugin pane open --plugin agentproxy --entrypoint sessions`.
* Daemon flags go in `$(herdr plugin config-dir agentproxy)/.env`:
  ```sh
  AGENTPROXY_SERVE_ARGS="--rex ws://127.0.0.1:9000/agents"
  AGENTPROXY_MIRROR=herdr
  ```

**Agent status in the sidebar.** Inside a herdr pane the foreground process is
`agentproxy`, not `claude`, so herdr's own detection can't see the agent. The attach client
reports for it via herdr's integration API:

```
herdr pane report-agent $HERDR_PANE_ID --source agentproxy --agent claude --state working|idle|blocked --seq N -- agentproxy attach NAME
herdr pane release-agent $HERDR_PANE_ID --source agentproxy --agent claude      # on detach/exit
```

The trailing resume command lets herdr re-attach the pane after a restore.

## herdr-core (`hc`) integration

```sh
hc run --bg --name rev agentproxy attach rev        # or start the daemon with --mirror hc
```

Inside an hc terminal (`$HC_TERMINAL_ID` set) the attach client emits the Program Status
Protocol, `ESC]7501;state=working:app=claude ESC\`, so hc / the Herdr app / the mobile app
show the state. If the agent emits OSC 7501 itself, agentproxy passes it through and also
treats it as the authoritative status.

## Windows

agentproxy runs on Windows 10 1809+ and Windows 11 (amd64, arm64). It uses ConPTY for the
session terminals and an AF_UNIX socket (`%USERPROFILE%\.agentproxy\agentproxy.sock`) for
the CLI, so the commands are the same as on macOS and Linux.

Install: `install.ps1` gets the zip for your CPU from GitHub Releases, checks its SHA-256
against `checksums.txt`, puts `agentproxy.exe` in `%LOCALAPPDATA%\Programs\agentproxy`,
adds that folder to your user `PATH` and prints the version. Options (set them before
`irm … | iex`): `$env:AGENTPROXY_VERSION = "v0.2.0"`, `$env:AGENTPROXY_INSTALL_DIR`,
`$env:AGENTPROXY_NO_MODIFY_PATH = "1"`.

```powershell
agentproxy serve --daemon --mirror hc
agentproxy spawn --name rev -- claude          # or: -- pwsh, -- cmd
agentproxy send rev --submit "review the diff"
agentproxy wait rev --until idle --timeout 15m
agentproxy text rev --lines 40
agentproxy attach rev                          # in Windows Terminal; Ctrl-\ detaches
taskkill /F /IM agentproxy.exe                 # stop the daemon (ends its sessions)
```

What works: the daemon (`serve --daemon` starts it with no console window; it keeps
running after you close the terminal or the ssh session), `spawn` / `run`, `send`, `text`,
`wait`, `kill`, `rm`, the HTTP API with the token, `attach` in Windows Terminal or any
console (raw VT input, size polled every 250 ms), and `--mirror hc` (herdr-core terminals
run `agentproxy.exe attach --sock … NAME`).

Differences from unix:

* `--mirror herdr` and `--mirror rex` work only if those tools exist on Windows.
* Signals: `INT` types Ctrl-C (0x03) into the console; `HUP`, `TERM` and `QUIT` close the
  pseudo console (the program gets `CTRL_CLOSE_EVENT`); `KILL` ends the whole process tree
  (a job object). `kill NAME` closes the console, then ends the tree after 3 s.
* A process killed by closing its console exits with code `0xC000013A` (3221225786).
* There is no daemon stop command. If the daemon stops, its sessions stop too.

## Rex integration

### Rex app: show every session as a Rex window (`--mirror rex`)

```sh
agentproxy serve --daemon --mirror hc,rex      # every new session opens in hc AND in Rex
agentproxy spawn --name test-1 --mirror rex -- claude
```

Each session opens as a new window in one Rex session (label `agentproxy`, made on
first use; change it with `--rex-session` or `AGENTPROXY_REX_SESSION`). The window runs
`agentproxy attach NAME`, so typing in Rex, hc, herdr or the CLI all goes to the same PTY.
agentproxy runs:

```
rex ls --json
rex window new -s <session id> NAME --focus=false --shell=none [-c DIR] -- /abs/agentproxy attach NAME
rex new agentproxy --window NAME --shell=none [-c DIR] -- /abs/agentproxy attach NAME   # first time
```

Mirrors for hc and Rex use the absolute path of the agentproxy binary, because those
servers have their own `PATH`. If the daemon uses a custom `AGENTPROXY_HOME` or
`AGENTPROXY_SOCK`, the viewer gets `AGENTPROXY_SOCK` passed on.

### Programmatic access (for a Rex server or any script)

Two ways in. Both share one command vocabulary. The current Rex app does not call
these itself yet; use `--mirror rex` above to see sessions in Rex.

### A. Rex calls agentproxy (HTTP + WebSocket on 127.0.0.1:7777)

Auth: `Authorization: Bearer $(agentproxy token)` or `?token=` (for WebSockets).

| Method & path | Body / query | |
|---|---|---|
| `GET  /v1/sessions` | | list |
| `POST /v1/sessions` | `{"name":"rev","cmd":["codex"],"cwd":"~/app","env":{},"mirror":"herdr"}` | spawn |
| `GET  /v1/sessions/{id}` | | info (id or name) |
| `POST /v1/sessions/{id}/input` | `{"text":"fix it","submit":true}` · `{"keys":["esc"]}` · `{"data_b64":"..."}` | type |
| `POST /v1/sessions/{id}/wait` | `{"until":"idle\|working\|blocked\|attention","timeout_ms":600000}` | block until state |
| `GET  /v1/sessions/{id}/text?lines=50` | | plain-text tail |
| `GET  /v1/sessions/{id}/replay?bytes=65536` | | raw scrollback bytes |
| `POST /v1/sessions/{id}/resize` | `{"cols":120,"rows":40}` | |
| `POST /v1/sessions/{id}/kill` | `{"signal":"INT"}` (empty = HUP→TERM→KILL) | |
| `DELETE /v1/sessions/{id}` | | kill + forget |
| `GET  /v1/sessions/{id}/attach` (WebSocket) | `?replay=65536&passive=1&cols=&rows=` | live stream |
| `GET  /v1/events` (SSE) | | `snapshot`, `session.created/status/exited/removed` |
| `POST /v1/rpc` | any command object below | generic |

Attach WebSocket: **binary frames = raw terminal bytes** (both directions). Text frames are
JSON: server sends `hello`, `status`, `exit`, `overflow`. The client may send
`{"type":"resize",...}` or `{"type":"input","text":...,"submit":true}`. Use `passive=1` for
headless consumers so Rex never fights a human over terminal size.

### B. agentproxy dials Rex (`serve --rex ws://127.0.0.1:9000/agents`)

One multiplexed WebSocket, auto-reconnect with backoff, `Authorization: Bearer
<--rex-token or agentproxy token>`.

proxy → Rex
```json
{"type":"hello","host":"mbp","version":"0.1.0","sessions":[...]}
{"type":"event","event":{"type":"session.status","session":{...},"time":"..."}}
{"type":"output","id":"s1a2b3c4d5","offset":10240,"data_b64":"..."}
{"type":"result","req":"r1","result":{...}}            // or "error":"..."
```
Rex → proxy (any command; `req` is echoed back)
```json
{"type":"spawn","req":"r1","spawn":{"name":"rev","cmd":["claude"],"cwd":"~/app"}}
{"type":"input","req":"r2","id":"rev","text":"run the tests","submit":true}
{"type":"wait","req":"r3","id":"rev","until":"idle","timeout_ms":900000}
{"type":"text","req":"r4","id":"rev","lines":80}
{"type":"list"} {"type":"get"} {"type":"resize"} {"type":"kill"} {"type":"remove"} {"type":"replay"}
{"type":"subscribe_output","value":false}               // events only, no raw bytes
```
`offset` is the session's byte position before the chunk; a gap means chunks were dropped
(slow consumer) — resync with `replay`.

Try it without Rex: `go run ./examples/fakerex` then `agentproxy serve --rex ws://127.0.0.1:9000/agents`.

## Behaviour notes

* **Status** = `working` while output flows, `idle` after `--idle-after` (1.5 s) of silence,
  `blocked` only when the agent reports it via OSC 7501. Spinner-based TUIs like Claude Code
  fit this well. `wait --until attention` returns on idle *or* blocked.
* **Size**: the most recent non-passive client sets the PTY size; attaching nudges a
  SIGWINCH so full-screen TUIs redraw for the new viewer.
* **`text`** is an approximation (escape codes stripped), not a rendered screen. If Rex needs
  an exact screen, feed the raw stream into a VT emulator on the Rex side.
* `submit:true` sends the text, waits 80 ms, then sends Enter, so TUIs don't treat it as a paste.
* Children get `AGENTPROXY_SESSION`, `TERM=xterm-256color` and keep `HERDR_SOCKET_PATH`.
  herdr pane/plugin variables are stripped so agents don't think they own a herdr pane.
* Socket path: macOS allows 103 bytes, Linux and Windows 107. `serve` stops with a clear error if
  `AGENTPROXY_SOCK` / `AGENTPROXY_HOME` makes the path longer.
* Security: the TCP API is token-gated and loopback by default; the unix socket is 0600
  (on Windows it is in your profile folder, which only you can read).
  Anyone with the token can type into your terminals, so don't bind it to 0.0.0.0.

## Layout

```
main.go        CLI, daemon, attach client
session.go     PTY sessions, scrollback ring, fan-out, status
api.go         HTTP / WebSocket / SSE API + shared command set
uplink.go      outbound Rex connection
herdr.go       herdr / hc / Rex mirroring + status reporting
platform_*.go  per-OS process start, signals, daemon start, resize watch
internal/pty   PTY + termios (linux, darwin), ConPTY + console (windows), no cgo
internal/ws    minimal RFC 6455 WebSocket
herdr-plugin/  herdr-plugin.toml + scripts
examples/fakerex  Rex stand-in for testing
skills/        agent skill (SKILL.md)
install.sh     release installer (macOS, Linux)
install.ps1    release installer (Windows)
.github/       CI and release workflows
```
