# fleet-central

The command is `fleet-central` (`fleet-central.exe` on Windows). The installers also create
`agent-proxy` and `agentproxy` (links on Unix, copies on Windows), so old commands, running daemons
and herdr resume commands keep working. Some identifiers keep the old spelling on purpose so existing
setups keep working: the `AGENTPROXY_*` environment variables, `~/.agentproxy`, the hc label
`agentproxy.session`, the Rex label `agentproxy:<id>` and session `agentproxy`, the Rex
actions `agentproxy_*`, and the herdr plugin id `agentproxy`.

A single Go daemon that **owns the PTYs** of your terminal and coding-agent CLIs
(Claude Code, Codex, Amp, plain shells…). Every frontend attaches to the same live
session as an equal client and can type into it:

```
                     ┌──────────────────────────── fleet-central serve ─────────────────────────┐
  claude / codex ◄──►│ PTY + 4 MB scrollback ring + status (output activity / OSC 7501)        │
                     │                                                                          │
                     │  unix socket ~/.agentproxy/agentproxy.sock   (CLI, herdr panes, hc)      │
                     │  http://127.0.0.1:7777  + bearer token        (Rex, browsers, scripts)   │
                     │  outbound ws:// uplink → Rex                  (optional)                 │
                     └───────▲───────────────────▲───────────────────────▲─────────────────────┘
                             │                   │                       │
                herdr pane:  │      hc terminal: │              Rex: HTTP/WS API or
      `fleet-central attach X`│ `fleet-central attach X`            the uplink protocol
```

* Pure Go standard library — no third-party modules (own PTY + WebSocket code).
* Linux, macOS and Windows 10 1809+ (arm64/amd64). Requires Go 1.22+ to build.
* Sessions survive every client: close herdr, restart Rex, the agent keeps running.

## Install

```sh
curl -fsSL https://raw.githubusercontent.com/MikeChongCan/fleet-central/main/install.sh | sh
fleet-central serve --daemon   # or: fleet-central serve (foreground, logs to stderr)
```

New sessions open in hc and in Rex by default (`--mirror hc,rex`). Use `--mirror none`
(or `AGENTPROXY_MIRROR=none`) to turn this off. A spawn or run can override it with `--mirror`.

* `run` inside an hc terminal, a Rex block or a herdr pane does not mirror into that same host.
  Your terminal already shows the session there. This also applies to an explicit `--mirror`.
* A mirror view does not take the PTY size from your terminal. It takes the size only when you
  type in it, or when no other (non-viewer) terminal is attached. See **Size** below.

These defaults and fixes (default `hc,rex`, `attach --viewer`, the host skip of `run`) apply only
after you restart the running daemon. `serve --daemon` does not restart a daemon that runs. There
is no stop command: kill the daemon process, then start it again. All its sessions stop with it,
so do this when they are done:

```sh
pkill -f 'fleet-central serve'; fleet-central serve --daemon
```

The script gets the right binary for macOS or Linux (arm64, amd64) from
[GitHub Releases](https://github.com/MikeChongCan/fleet-central/releases), checks its
SHA-256 and puts it in `~/.local/bin`. Set `AGENTPROXY_INSTALL_DIR` for another folder or
`AGENTPROXY_VERSION=v0.2.0` for a fixed version. herdr's resume command needs
`fleet-central` on your `PATH`.

Windows (PowerShell):

```powershell
irm https://raw.githubusercontent.com/MikeChongCan/fleet-central/main/install.ps1 | iex
fleet-central serve --daemon --mirror hc
```

See [Windows](#windows) for details.

From source (Go 1.22+):

```sh
git clone https://github.com/MikeChongCan/fleet-central && cd fleet-central
go build -o ~/.local/bin/fleet-central .
```

Logs (daemon mode): `~/.agentproxy/agentproxy.log`. Token: `fleet-central token`.

### Agent skill

`skills/fleet-central/SKILL.md` teaches a coding agent (Claude Code and others) to use
fleet-central. Install it for Claude Code:

```sh
mkdir -p ~/.claude/skills && cp -R skills/fleet-central ~/.claude/skills/
```

### Release

Push a tag like `v0.2.0`. The `release` workflow runs the tests, builds the macOS and Linux
`.tar.gz` and Windows `.zip` files (arm64, amd64) and publishes them with `checksums.txt`
on GitHub Releases.

## Everyday use

```sh
fleet-central run -- claude                     # start + attach here (Ctrl-\ detaches, agent keeps running)
fleet-central spawn --name rev -- codex         # start in background
fleet-central ls
fleet-central attach rev                        # from any terminal, herdr pane or hc terminal
fleet-central send rev --submit "review the diff in src/"
fleet-central wait rev --until idle --timeout 15m
fleet-central text rev --lines 40               # plain-text tail (ANSI stripped)
fleet-central send rev --keys esc               # keys: enter esc tab up down ctrl+c shift+tab …
fleet-central kill rev ; fleet-central rm rev
fleet-central open rev --in hc,rex              # open in hosts; an open view gives exists / focused
```

Session names are 1–32 characters of `a-z 0-9 - _` and start with a letter or digit (the
rule hc uses). A name shaped like a session ID (`s` + 10 hex digits) is rejected. Without
`--name`, fleet-central makes one from the command, like `claude-1`. Every command takes a
name or an ID.

## Fleet subcommands

These commands turn one machine into a fleet. Design: `docs/design/fleet-subcommands.md`.
All files live in `~/.agentproxy/` (`AGENTPROXY_HOME`). `AGENTPROXY_HOME` must be a private directory (only your user can read it): it holds the API token, profiles and carry files.

### Launch profiles (`profile`)

`profiles.json` (optional) names a command with its environment. Built-in profiles exist
without the file: `claude`, `codex`, `agy`, and `shell` (your `$SHELL`, or `cmd.exe`). A profile in
the file with the same name replaces the built-in one.

```json
{ "profiles": { "deepseek-claude": {
    "cmd": ["claude", "--disallowedTools", "WebSearch"],
    "env": { "ANTHROPIC_BASE_URL": "https://tg.example/v1" },
    "env_files": { "ANTHROPIC_AUTH_TOKEN": "~/.config/token-gate/key" },
    "unset": ["ANTHROPIC_API_KEY"],
    "config_dir": "~/.claude-azure",
    "mirror": "hc,rex" } } }
```

- `cmd` is the full argv. Permission flags are never added for you.
- `env_files`: the daemon reads each file when it spawns, trims it, and gives the value only to
  the child environment. The value is never in argv, logs, `ls`, `profile show` or API output.
  A missing or empty file fails the spawn with an error that names the file. The path must be
  absolute or start with `~` (a relative path would differ between the CLI and the daemon).
- `unset` removes variables from the child. It applies to the final environment: the inherited
  one, the profile `env`, the `env_files` and `--env`. `config_dir` sets `CLAUDE_CONFIG_DIR`.
  `--account main` always removes `CLAUDE_CONFIG_DIR`, and a numbered account always sets it. On
  Windows, names are compared without case. `mirror` is the default `--mirror`.
- A daemon from before profiles ignores `--profile` and `--account`: the CLI checks `/v1/health`
  (`features`) and refuses with a "daemon too old, restart it" error. It never restarts the
  daemon, because that would kill its sessions.

```sh
fleet-central profile ls [--json]
fleet-central profile show deepseek-claude       # shows each env_files path and if it exists
fleet-central spawn --profile deepseek-claude --name ds [--account auto] [--mirror hc] [-- extra args]
```

The API takes `profile` in the spawn options. The daemon looks it up in its own profiles file,
so a caller can only pick a configured profile. `ls` shows `PROFILE` and `ACCOUNT` columns.

### Claude accounts (`account`)

A port of `cc-lb`. Accounts are `main` (`~/.claude`) and every `~/.claude-account<N>` folder
(name: `N`). The OAuth token comes from the macOS Keychain (service `Claude Code-credentials`, or
`Claude Code-credentials-<first 8 hex of sha256(dir path)>`) or, on other systems, from
`<dir>/.credentials.json`. It is used only for one request to the usage API and never printed.

```sh
fleet-central account ls [--json]     # NAME DIR REMAINING NOTE; skipped accounts show the reason
fleet-central account pick [--json]   # the usable account with the most quota left; exit 1 if none
fleet-central spawn --profile claude --account auto   # or main, or N
```

Remaining quota: five-hour window `100 - utilization`; if the account has only a seven-day window,
day N of it has a budget of `min(100, N*20)` percent. A locked window, a used-up week, an expired
or locked token, or a failed request makes the account unusable. `--account` sets
`CLAUDE_CONFIG_DIR` (`main` removes it) and wins over a profile's `config_dir`.

### Machines (`machine`, `--on`)

`machines.json`: `{"machines":[{"name":"pika","ssh":"pika"},{"name":"win","ssh":"mike-win-laptop","os":"windows"}]}`.

```sh
fleet-central machine add pika [--ssh TARGET] [--os darwin|linux|windows]   # os is detected if missing
fleet-central machine ls [--json]
fleet-central machine rm pika
fleet-central ls --on pika            # also: spawn send text wait kill rm open version
fleet-central profile ls --on pika    # also: account ls|pick
fleet-central attach --on pika rev    # ssh -t pika fleet-central attach rev
```

`--on NAME` runs `ssh -o BatchMode=yes -o ConnectTimeout=10 TARGET fleet-central __exec` and sends the
real argv as JSON on stdin, so no shell quoting is needed (Windows `cmd.exe` works). The remote
exit code, stdout and stderr pass through. If the remote has no `fleet-central`, the error says to
run `fleet-central sync --on NAME`.

`--on` is read only among the flags of fleet-central: for `spawn` only before the command (the
command and its arguments, or everything after `--`, belong to the child) and for `send` only
before the text.

For tests and special installs, a machine can have `"bin"` (the path of the remote binary: letters,
digits and `_ . / : + @ ~ -` only (and `\` for a machine with `os` windows), no spaces, quotes or shell characters, no leading `-`; or set
`AGENTPROXY_REMOTE_BIN` for all machines) and `"env"` (variables set for each remote
command, for example `AGENTPROXY_HOME`, `AGENTPROXY_LISTEN` and `AGENTPROXY_MIRROR=none` for a
separate remote daemon). Set `AGENTPROXY_MIRROR=none` for a test daemon, or it opens windows in
your real hc and Rex. Also unset `AGENTPROXY_SOCK`, or set it to a path in the test home. Do this
for the daemon start and for each later command: `AGENTPROXY_SOCK` overrides `AGENTPROXY_HOME`.
`machine add NAME --bin PATH --env K=V` writes them. `attach --on` ignores `env`.

### `status`

```sh
fleet-central status [--all] [--json]   # MACHINE NAME STATUS SOURCE ACCOUNT CLIENTS AGE CMD
```

Without `--all`: this machine. With `--all`: every machine (`ls --json` over ssh, in parallel, 15 s
each). Order: blocked, working, idle, exited, then unreachable machines (one row with the error).
Exit 0 unless every machine fails.

### `sync`

```sh
fleet-central sync --check            # ok vX | drift vY | unreachable ...; exit 1 on drift
fleet-central sync [--on NAME] [--profiles]
```

Makes each machine run this release. On a mismatch it runs the release installer on the remote at
this exact version: Unix downloads `install.sh` to a temp file and runs it (a failed download is an
error); Windows runs `powershell -EncodedCommand`. With a machine `bin`, the installer gets that
folder (`AGENTPROXY_INSTALL_DIR`). A new binary on disk does not change the running daemon:
`version --json` shows `"daemon"` (and `"daemon_error"` if the probe failed; a machine with `env` is probed with that env), and sync reports `ok vX (daemon vY: restart needed)` or `(daemon probe failed: ...)` as drift
(exit 1). A `bin` that is not named `fleet-central` (`fleet-central.exe`) cannot be updated by sync. It never kills sessions; restart the daemon yourself when they are done.
A local `-dev` build is refused. `--profiles` also copies `profiles.json` (mode 0600) and lists
the `env_files` that are missing on the remote. It never copies the key files.

### `carry`

```sh
fleet-central carry rev [--lines 400] [--profile P] [--account A] [--name NEW] [--kill-old]
```

Checks the name, profile and account first. Then it writes the plain-text tail of `rev` to a new
file `~/.agentproxy/carry/<new-name>.md` (absolute path, created exclusively with mode 0600; if the
name is taken it uses `<new-name>-2.md` and so on), starts a new session with the same profile or
command (the account is kept only if the profile is the same), waits until it is idle (60 s), then sends
one line: `Read <file>. It is the end of my previous session "rev". Continue that work from there.`
`--kill-old` kills `rev` after the send. The new session's name and ID are printed.

## Open a session in a host (`open`)

```sh
fleet-central open rev --in hc,rex,herdr
```

`open` runs in the daemon, so the daemon's `--hc-bin`, `--rex-bin`, `--rex-session` and
`--herdr-bin` apply. It is served only on the unix socket, never on the TCP API, `/v1/rpc`
or the Rex uplink, because it starts host programs. It prints one line per host:

* `created`: a new view.
* `exists`: a live view of this session is open (hc has no focus command; Rex with focus off).
* `focused`: Rex had a live view and focused its window.

hc and Rex find a view by the session ID (hc label `agentproxy.session=<id>`, Rex block
label `agentproxy:<id>`), so `open` twice does not make a second view. herdr has no label
lookup, so `open --in herdr` always makes a new tab. `herdr-open NAME` is the same as
`open NAME --in herdr`. The tab opens in the caller's herdr session (`HERDR_SOCKET_PATH`
is sent to the daemon). Exited sessions are rejected. If the running daemon is older and
has no `open`, restart it (`herdr-open` and `pick --herdr` then fall back to the old way).

Every view runs `/abs/path/fleet-central attach --viewer --sock <daemon socket> <session id>`, so a
view never binds to a name that a new session reused, and never to another daemon.
Closing a view only detaches. Only `kill`, `rm` or the program's exit ends a session, and
then each view ends with it: hc removes the terminal (`--rm`) and Rex closes the block.

## herdr (TUI / desktop) integration

**Plugin** (`herdr-plugin/`):

```sh
herdr plugin link /path/to/fleet-central/herdr-plugin     # dev
# or push it to GitHub with the topic `herdr-plugin` and: herdr plugin install you/fleet-central/herdr-plugin
```

* `[[startup]]` starts the daemon with `--mirror herdr`, so **any session Rex starts appears
  as a new herdr tab automatically**. The plugin's own "new" actions focus the new tab;
  other mirrors do not.
* Actions: *new Claude Code session*, *new Codex session*, *new shared shell* (bind with
  `[[keys.command]] type = "plugin_action" command = "agentproxy.new-claude"`).
* Popup pane `sessions`: `herdr plugin pane open --plugin agentproxy --entrypoint sessions`.
* Daemon flags go in `$(herdr plugin config-dir agentproxy)/.env`:
  ```sh
  AGENTPROXY_SERVE_ARGS="--rex ws://127.0.0.1:9000/agents"
  AGENTPROXY_MIRROR=herdr
  ```

**Agent status in the sidebar.** Inside a herdr pane the foreground process is
`fleet-central`, not `claude`, so herdr's own detection can't see the agent. The attach client
reports for it via herdr's integration API:

```
herdr pane report-agent $HERDR_PANE_ID --source agentproxy --agent claude --state working|idle|blocked --seq N -- fleet-central attach --sock S ID
herdr pane release-agent $HERDR_PANE_ID --source agentproxy --agent claude --seq N    # on detach/exit
```

One worker sends the calls in order, with one rising `--seq`. Every report carries the
resume command, which lets herdr re-attach the pane after a restore.

## herdr-core (`hc`) integration

```sh
fleet-central serve --daemon --mirror hc       # only hc (the default is hc,rex)
fleet-central open rev --in hc                  # or open one session on demand
```

fleet-central runs:

```
hc ls --json --label agentproxy.session=<id>          # an open view gives "exists"
hc run --bg --rm --no-parent --outlive-parent --cwd <session cwd> --name <name> \
  --label agentproxy.session=<id> -- /abs/fleet-central attach --viewer --sock <socket> <id>
```

The terminal is named like the session. If another live hc terminal has that name, it is
`<name, cut to 20>-<id>`, and if that also clashes, `ap-<id>`. `--no-parent
--outlive-parent` keeps the view alive when the terminal that started the daemon ends, and
`--rm` removes it when the session ends. `hc get <name> --json` shows the label and the
status.

Status in hc and Rex: see [Status](#status).

### Herdr desktop app

hc views also show in the Herdr app: each one gets the labels `herdr.space=agentproxy` and
`herdr.tab=<session id>`, so the app shows a space named **agentproxy** with one tab per
session. Pick another space with `--herdr-space NAME` (or `AGENTPROXY_HERDR_SPACE`). An empty
value (`--herdr-space ""`) keeps hc views out of the Herdr app.

## Windows

fleet-central runs on Windows 10 1809+ and Windows 11 (amd64, arm64). It uses ConPTY for the
session terminals and an AF_UNIX socket (`%USERPROFILE%\.agentproxy\agentproxy.sock`) for
the CLI, so the commands are the same as on macOS and Linux.

Install: `install.ps1` gets the zip for your CPU from GitHub Releases, checks its SHA-256
against `checksums.txt`, puts `fleet-central.exe` in `%LOCALAPPDATA%\Programs\fleet-central`,
adds that folder to your user `PATH` and prints the version. Options (set them before
`irm … | iex`): `$env:AGENTPROXY_VERSION = "v0.2.0"`, `$env:AGENTPROXY_INSTALL_DIR`,
`$env:AGENTPROXY_NO_MODIFY_PATH = "1"`.

```powershell
fleet-central serve --daemon --mirror hc
fleet-central spawn --name rev -- claude         # or: -- pwsh, -- cmd
fleet-central send rev --submit "review the diff"
fleet-central wait rev --until idle --timeout 15m
fleet-central text rev --lines 40
fleet-central attach rev                          # in Windows Terminal; Ctrl-\ detaches
taskkill /F /IM fleet-central.exe                 # stop the daemon (ends its sessions)
```

What works: the daemon (`serve --daemon` starts it with no console window; it keeps
running after you close the terminal or the ssh session), `spawn` / `run`, `send`, `text`,
`wait`, `kill`, `rm`, the HTTP API with the token, `attach` in Windows Terminal or any
console (raw VT input, size polled every 250 ms), and `--mirror hc` / `open --in hc`
(herdr-core terminals run `fleet-central.exe attach --viewer --sock … ID`). If `hc.exe` is not on the
daemon's `PATH`, pass `--hc-bin`.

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
fleet-central serve --daemon                    # default --mirror hc,rex: every new session opens in hc AND in Rex
fleet-central spawn --name test-1 --mirror rex -- claude
```

Each session opens as a new window in one Rex session (label `agentproxy`, made on
first use; change it with `--rex-session` or `AGENTPROXY_REX_SESSION`, a label or a full
session ID). The window has one terminal block labeled `agentproxy:<id>` that runs the
viewer, so typing in Rex, hc, herdr or the CLI all goes to the same PTY. A mirror does not
take focus; `open` does. fleet-central runs:

```
rex ls --json                                    # find the session by label or ID
rex window ls -s <sid> --json                    # find a block labeled agentproxy:<id>
rex api call -s <sid> com.superlogical.terminal.process '{"block_id":B,"args":{}}'
rex api call -s <sid> session.focus_block '{"block_id":B}'      # live view, open
rex api call -s <sid> block.close '{"block_id":B}'              # dead view (exited, still shown)
rex api call -s <sid> session.new_window '{"window_label":NAME,"focus":false,"layout":{"block":{
  "flavor":"com.superlogical.terminal.shell","label":"agentproxy:<id>",
  "options":{"command":["/abs/fleet-central","attach","--viewer","--sock",S,"<id>"],"shell":"none","cwd":DIR}}}}'
rex api call session.create '{"label":"agentproxy","initial_windows":[...]}'   # first time
```

Mirrors for hc and Rex use the absolute path of the fleet-central binary, because those
servers have their own `PATH`. Mirror and `open` views run `attach --viewer`: a viewer does not
take the PTY size until you type in it. Rex closes a block when its program ends, except after a
failure in the first 250 ms (so you can read the error).

### Rex actions (Lua)

`rex/agent-proxy.lua` (in the repo and in each release archive) adds three Rex actions:

| Action | What it does |
|---|---|
| `agentproxy_open` | pick a session, then `fleet-central open <id> --in rex` |
| `agentproxy_new` | pick Claude Code, Codex or a shell, then `fleet-central spawn --mirror rex -- <cmd>` |
| `agentproxy_kill` | pick a session, then `fleet-central kill <id>` |

Install: add one line to `~/.config/rex/init.lua`, then run `rex config reload`:

```lua
dofile("/path/to/fleet-central/rex/agent-proxy.lua")
```

Rex runs programs with its own `PATH`. If it cannot find `fleet-central`, set
`AGENTPROXY_BIN` for the Rex server. Each action also takes its choice as an argument,
which skips the picker: `rex do agentproxy_open id=s1a2b3c4d5`,
`rex do agentproxy_new agent=codex cwd=~/app`, `rex do agentproxy_kill id=s1a2b3c4d5`.

### Programmatic access (for a Rex server or any script)

Two ways in. Both share one command vocabulary. The current Rex app does not call
these itself yet; use `--mirror rex` above to see sessions in Rex.

### A. Rex calls fleet-central (HTTP + WebSocket on 127.0.0.1:7777)

Auth: `Authorization: Bearer $(fleet-central token)` or `?token=` (for WebSockets).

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

### B. fleet-central dials Rex (`serve --rex ws://127.0.0.1:9000/agents`)

One multiplexed WebSocket, auto-reconnect with backoff, `Authorization: Bearer
<--rex-token or fleet-central token>`.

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

Try it without Rex: `go run ./examples/fakerex` then `fleet-central serve --rex ws://127.0.0.1:9000/agents`.

## Status

Live states are `working`, `idle` and `blocked`. `ls` also shows `exited(N)`. The JSON
`source` field says where the state comes from:

* `heuristic`: `working` while output flows, `idle` after `--idle-after` (1.5 s) of silence.
* `osc`: the program reports its own state with OSC 7501 (the herdr-core Program Status
  Protocol), for example Claude Code: `ESC]7501;state=blocked:kind=permission:app=claude-code:msg=<base64>ESC\`.
  After the first valid record, the program's state wins until it exits.

OSC 7501 states map like this: `working`/`busy`/`running` → `working`;
`blocked`/`needs_input`/`waiting`/`needs-you`/`error` → `blocked`; `idle`/`done`/`ready` →
`idle`. A record with another state, or with a `msg` that is not base64 (hc and Rex reject
it), is ignored.

Inside an hc terminal (`$HC_TERMINAL_ID`) or a Rex block (`$REX_BLOCK`), the attach client
tells the host the state with OSC 7501, so hc, the Herdr apps and Rex show it
(`hc get NAME --json`, Rex `com.superlogical.terminal.program_status`):

* `source=heuristic`: it writes `state=<s>:app=<agent>`.
* `source=osc`: the program's own records (with `kind`, `msg`, `progress`) reach the host
  in the output. When a view attaches, it writes the last record once.

It writes these only between escape sequences, never inside one, and never `unknown`.

## Behaviour notes

* **Status**: see [Status](#status). `wait --until attention` returns on idle *or* blocked.
* **Size** (best effort): the PTY has the size of the last client a person typed in. If
  nobody typed, it has the size of the last ordinary client that attached. If only mirror
  viewers (`attach --viewer`) are attached, it has the size of the last viewer that attached.
  Passive clients never set the size. The other views show output made for that size until someone types in them.
  Replies a terminal sends on its own (cursor position, device attributes, focus in/out,
  OSC and DCS answers) do not count as typing; arrow keys and all other keys do. Attaching
  nudges a SIGWINCH so full-screen TUIs redraw. `POST /v1/sessions/{id}/resize` sets the size
  directly; that size stays until the owner resizes or another client becomes the owner.
* **`text`** is an approximation (escape codes stripped), not a rendered screen. If Rex needs
  an exact screen, feed the raw stream into a VT emulator on the Rex side.
* `submit:true` sends the text, waits 80 ms, then sends Enter, so TUIs don't treat it as a paste.
* Children get `AGENTPROXY_SESSION`, `AGENTPROXY_SESSION_ID`, `TERM=xterm-256color` and keep `HERDR_SOCKET_PATH`.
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
herdr.go       open / mirror into hc, Rex and herdr
profiles.go    launch profiles (profile, spawn --profile)
account.go     Claude account quota (account, spawn --account)
machine.go     machines, --on over ssh, hidden __exec / __write-profiles
status.go      status [--all]
sync.go        sync [--check] [--on] [--profiles]
carry.go       carry NAME
platform_*.go  per-OS process start, signals, daemon start, resize watch
internal/pty   PTY + termios (linux, darwin), ConPTY + console (windows), no cgo
internal/ws    minimal RFC 6455 WebSocket
reporter.go    attach client status reporting (OSC 7501, herdr)
herdr-plugin/  herdr-plugin.toml + scripts
rex/           Rex Lua actions (agent-proxy.lua; the file keeps its name)
examples/fakerex  Rex stand-in for testing
skills/        agent skill (SKILL.md)
install.sh     release installer (macOS, Linux)
install.ps1    release installer (Windows)
.github/       CI and release workflows
```
