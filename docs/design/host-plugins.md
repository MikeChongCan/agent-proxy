# Design: agent-proxy as an hc and Rex plugin

Issue: #1. Revision 4 (after sol-loop rounds 1–3: Sol S1–S18, agy G1–G15). Platforms: macOS, Linux; hc
parts also on Windows.

## 1. Problem

v0.1.0 mirrors each session into hc and Rex by shelling out. That works, but these defects exist (read in
code or reproduced):

| # | Defect | Where |
|---|---|---|
| D1 | `attach` sends `state=unknown`, which is not a valid OSC 7501 state. An unknown child state also becomes `unknown` and sets OSC authority. | `herdr.go` report, `session.go` normalizeState |
| D2 | Rex views never show agent state: the reporter sends OSC only when `HC_TERMINAL_ID` is set. Rex sets `REX_BLOCK`. | `newStatusReporter` |
| D3 | A child's rich OSC 7501 (kind, msg, progress) reaches the host through the raw stream. The attach client then sends a poorer record and the rich fields are lost. | reporter |
| D4 | 30 s after the last OSC report, the output heuristic overrides an agent that reports its own state. | `statusLoop` |
| D5 | herdr `--seq` is `UnixMilli()` and reports run in separate goroutines. Reports can collide or overtake each other, and the first report is the only one that carries the resume command. | `report`, `release` |
| D6 | Views bind by **name**. A stale view or resume command can attach to a new session that reused the name. | `herdrOpen`, `hcOpen`, `rexOpen`, `attachSession`, `cmdRun`, `cmdPick`, `cmdHerdrOpen` |
| D7 | Names can hold characters hc rejects. Then the hc mirror fails. | `Spawn` name check and auto-names |
| D8 | Two mirrors with different sizes fight over the PTY size. The last attach wins, and the other view shows a broken TUI. | attach and resize in `api.go`/`session.go` |
| D9 | Finished viewers stay in `hc ls --all`. hc mirrors inherit the daemon's hc parent when `serve` was auto-started in an hc terminal, so they die with that terminal. They also use the daemon's cwd. | `hcOpen` |
| D10 | You cannot open an existing session in a host on demand. | CLI |
| D11 | The OSC scanner loses an ST-terminated record when `ESC \` is split between two reads. It also loses records of 256 bytes or more that span reads. | `scanOSCLocked` |

## 2. Facts about the hosts (verified locally)

- **hc 0.1.22**: `hc run --bg --rm --no-parent --outlive-parent --cwd D --name N --label K=V [--] ARGV`,
  `hc ls --json --label K=V`, `hc get N --json` (shows labels and status). Names: 1–32 of `a-z0-9-_`. hc
  parses OSC 7501 from the program in its terminal. hc has no "focus" command. The same CLI ships on Windows.
- **Rex 0.1.0-preview.25**: `rex api call -s SESSION session.new_window '{window_label, focus, layout:{block:{flavor,
  label, options}}}'`. A block can carry a **label**. `rex window ls -s SESSION --json` lists windows and
  their blocks with labels. Terminal blocks parse OSC 7501 (`com.superlogical.terminal.program_status`).
  Lua actions live in `~/.config/rex/init.lua` (`rex.action`, `rex.ui.pick`). No external block providers exist.
- **herdr 0.9.5**: `pane report-agent --state idle|working|blocked|unknown --seq N -- RESUME…` and
  `pane release-agent`. The first word of the resume command must be a plain command.
- `agent-proxy attach` already accepts `--sock PATH`.

## 3. Decisions

### 3.1 One owner
agent-proxy owns the process, PTY, scrollback, input, size and status. Hosts own views. When a view closes
(viewer killed, tab closed, `Ctrl-\`), the client only detaches. Only `kill`/`rm` or the child's exit ends a
session. This is the current behavior. A test now locks it in.

### 3.2 Bind by session ID (D6)
- Generated viewer commands are always `<abs agent-proxy> attach --viewer --sock <daemon's effective socket> <id>`
  (`--viewer`: the view takes the PTY size only after a person types in it, or when no non-viewer terminal is
  attached). Resume commands are `<agent-proxy> attach --sock <daemon's effective socket> <id>`,
  so a host's own `AGENTPROXY_SOCK`/`AGENTPROXY_HOME` cannot point the viewer at another daemon. The daemon
  makes the socket path absolute at startup, because viewers run in the session's cwd. The `env`
  wrapper is removed, so `agent-proxy` stays the first word for herdr.
- Names shaped like an ID (`^s[0-9a-f]{10}$`) are rejected, so a name can never capture an ID lookup.
- `attachSession` sets the reporter's session to `hello.session.id`. `cmdRun`, `cmdPick`, `cmdHerdrOpen`,
  `herdrOpen`, `hcOpen`, `rexOpen` and the Rex plugin pass IDs. Names are only for display.

### 3.3 Use the host CLIs, no reconciliation
We do not write an hc OpenRPC client or emulate a Rex host. The CLIs give labels, lifetime flags and JSON,
and they work on Windows. Nothing needs event reconciliation, for these reasons:
- A view is created once (at spawn or by `open`).
- A view exits when its session exits, because `attach` ends.
- hc removes the finished viewer (`--rm`).
- A Rex block without `keep-open` closes with its program. (QA checks exit code 0, a nonzero code and daemon loss.)
- `open` finds existing views by ID label, so a stray view is never mistaken for a live one.

### 3.4 Status (D1–D5, D11)
Canonical live states: `idle | working | blocked`, plus `source: heuristic | osc`. `SessionInfo.Status`
keeps `exited` at the end. That is not a breaking change.

Daemon:
- **Scanner (D11).** Keep the tail from the last `ESC ]` that has no terminator, or a lone `ESC` that is
  the final byte (so a split between `ESC` and `]` or between `ESC` and `\` both survive), with a 4 KiB cap.
  Accept both BEL and `ESC \`.
- **Mapping.** `normalizeState(v) (state, ok)`:
  - working / busy / running → `working`
  - blocked / needs_input / waiting / needs-you / error → `blocked` (the user must look)
  - idle / done / ready → `idle`
  - anything else → `ok=false`: ignored, and it does not set authority (D1).
- **Authority (D4).** After the first valid OSC 7501 record, `source=osc` is sticky until exit. The 30 s
  decay is removed. The last raw valid payload `lastOSC` is stored every time, even when the state does not
  change.
- **Status events.** Subscriber status events carry `{status, source}`. `setStatusLocked` also notifies
  when only `source` changes.
- **Attach snapshot.** Under one lock, `Attach` captures the replay bytes, status, source and lastOSC, and
  subscribes. The WebSocket then sends, in order: `hello` (session info), the replay binary, then the
  **initial `status` message, extended with `source` and `osc`**, then live data and events. Live bytes
  queued after subscribe always come after it. This is the message order the server already uses, so mixed
  versions work: an old client ignores the new fields, and a new client treats a missing `source` as
  `heuristic`.
- **Status events and bytes share one queue** per subscriber, so a status event is delivered in order with
  the PTY bytes around it (today they are separate channels).

Attach client (reporter). OSC is on when `HC_TERMINAL_ID` **or** `REX_BLOCK` is set (D2). herdr reporting is
on when `HERDR_PANE_ID` is set.
- **Safe boundary.** The client runs a minimal escape-sequence state machine over every byte it writes to
  stdout (ground, ESC, CSI, OSC, DCS/SOS/PM/APC, string-terminator). It writes a synthetic OSC only in the
  ground state. Otherwise it holds the OSC (keeping only the newest one) and writes it as soon as the stream
  returns to ground. This covers the replay boundary and live updates during long sequences. The same
  machine sees each raw OSC 7501 record that the child sends. When one completes, any held synthetic OSC is
  dropped, because the child's record is newer.
- On the initial `status`:
  - `source=osc` with osc: write that raw payload once, so the host sees the child's rich record (D3).
  - `source=heuristic`: write `state=<s>:app=<agent>`.
- On a live `status`:
  - `source=osc`: write nothing. The raw stream already carries the child's record (D3).
  - `source=heuristic`: write `state=<s>:app=<agent>`. `unknown` is never written (D1).
- The client sends no exit OSC. When the session exits, the viewer ends and the host view goes away.
- herdr: a single worker goroutine sends `report-agent`/`release-agent` in order, with a 5 s timeout per call.
  `seq` comes from one counter shared by report and release, starting at `UnixMilli()*1000` (D5). Every
  `report-agent` carries the resume command, so ordering never loses it. `finish()` runs once (`sync.Once`)
  and calls release synchronously before exit.

### 3.5 Host-safe names (D7)
- Valid: `^[a-z0-9][a-z0-9_-]{0,31}$`, and not ID-shaped. Explicit invalid names are rejected with the
  rule in the error.
- Auto-names:
  1. Lower-case the command base name.
  2. Replace each run of invalid characters with `-`.
  3. Strip leading characters outside `[a-z0-9]`. If nothing is left, use `s`.
  4. Truncate to `32 - len("-<n>")`, trim a trailing `-`, then append `-<n>`.

  The loop ends because `n` grows and the suffix always fits.

### 3.6 PTY size follows the active human (D8), best effort
Per subscriber: `passive`, `cols`, `rows`, `attachSeq`, `typedSeq`, from a monotonic counter on the session.
- A candidate is a non-passive subscriber with a size greater than 0×0.
- **Owner** = the candidate with the highest `typedSeq`. If no candidate has typed, it is the candidate with
  the highest `attachSeq`.
- **Human input.** A binary frame or `input` message counts as typing unless the frame consists only of
  terminal replies: CPR `ESC[n;mR`, DA `ESC[?…c` / `ESC[>…c`, DSR `ESC[…n`, focus `ESC[I` / `ESC[O`, OSC
  `ESC]…(BEL|ESC\)`, DCS `ESC P…ESC\`. Arrow keys and all other bytes count. This is a best-effort
  heuristic. It is documented as such.
- When a subscriber becomes the owner (it types, attaches while no one has typed, or the owner leaves), its
  stored size is applied **before** its input is written.
- A resize from a non-owner is only stored.
- Every subscriber removal (`Detach` and overflow `dropLocked`) re-elects the owner. The PTY output loop
  never waits on `sizeMu`: an overflow removal starts re-election in its own goroutine, so a blocked input
  write cannot stop the daemon from draining the child's output.
- A `sizeMu` serializes election, `SetSize`, the redraw nudge **and the input write that caused the
  election**, so A's input cannot land at B's size and a stale resize cannot land after a handoff. Nothing is
  applied after exit.
- The HTTP `POST /resize` (API client, no subscriber) sets the size directly and does not change ownership.
  The size is applied again only when the owner resizes or the owner changes, so a non-owner's resize or
  detach does not undo it.
- The non-owner view shows output formatted for the owner's size. That is documented.

### 3.7 `agent-proxy open NAME|ID --in hc,rex,herdr` (D9, D10)
- Runs **in the daemon**, through a new command `open`, so the daemon's `--hc-bin`, `--rex-bin`,
  `--rex-session` and `--herdr-bin` apply. It is served **only on the unix socket**. It is refused on the TCP
  API, `/v1/rpc` and the uplink, because it launches host programs.
- `--in` is required. Exited sessions are rejected. The result is one entry per target: `{target, action:
  created|exists|focused, error?}`.
- `herdr-open` becomes an alias for `open --in herdr`. If the running daemon is older and has no `open`
  endpoint (404), `herdr-open` and `pick --herdr` fall back to the old local path. `open` itself then
  fails with "daemon too old: restart it (agent-proxy serve --daemon after stopping the old one)".
- Spawn-time mirrors call the same code with `focus=false`, except for the herdr plugin's own "new"
  action (`--origin herdr-plugin`), which keeps focus as today. `open` uses `focus=true`.
- One mutex per target serializes lookup and create in the daemon (mirror and `open` in the same process).
- **hc.**
  1. Look up `hc ls --json --label agentproxy.session=<id>`. If it lists a live terminal, return `exists`.
     hc has no focus command.
  2. Otherwise run `hc run --bg --rm --no-parent --outlive-parent --cwd <session cwd> --name <hcName>
     --label agentproxy.session=<id> -- <attach argv>`.
  3. `hcName` = the session name. If `hc get <name>` shows a live terminal, use
     `<name truncated to 20>-<id>` (at most 32 characters). If `hc run` still fails with a name conflict
     (another hc client won a race), retry once with `ap-<id>` (14 characters). Then report the error.
- **Rex.**
  1. Find the Rex session by label **or full session ID** (`--rex-session`, default `agentproxy`).
  2. Look in `rex window ls --json` for a block labeled `agentproxy:<id>`. Use
     `com.superlogical.terminal.process` to classify it:
     - A running child: live.
     - No child but a `last_exit`: dead. A dead match is closed (`block.close`).
     - Neither (still starting): treated as live.
     For a live match: with focus on, focus its window and return `focused`. With focus off, return `exists`.
  3. Otherwise call `session.new_window` with `window_label=<name>`, block label `agentproxy:<id>`, flavor
     terminal shell, `shell: none`, the attach command, the session's cwd, and `focus`.
  4. If the Rex session is missing, create it with the same layout (`session.create`), so no stray shell
     window is left.

  The implementation verifies the exact option shape with `rex api describe` and a live call.
- **herdr**: as today (`tab create` + `pane run`), routed through `runCmd`/`runOut`. It is **not**
  idempotent (herdr has no label lookup). That is documented.

### 3.8 Shipped plugin file
- `rex/agent-proxy.lua` (in the repo and the release archive) defines three Rex actions:
  - `agentproxy-open`: pick a session (from `agent-proxy ls --json`; label = name, value = ID), then
    `agent-proxy open <id> --in rex`.
  - `agentproxy-new`: pick claude, codex or shell, then `agent-proxy spawn --mirror rex -- <cmd>`.
  - `agentproxy-kill`: pick a session, then `agent-proxy kill <id>`.

  Install it with one documented `dofile("…/agent-proxy.lua")` line in `~/.config/rex/init.lua`. All three
  actions are required. The implementation first verifies the Lua process and picker APIs (`rex.exec`,
  `rex.ui.pick`) with `rex do -e`. Only if Rex 0.1.0-preview.25 cannot run a program and read its stdout
  is the module cut from this PR. In that case, a follow-up issue is filed and the cut is stated in the PR.

## 4. Out of scope (declined, with reason)

- hc OpenRPC client, `events.subscribe` reconciliation, `doc.set`: no stale state can exist (3.3).
- Native Rex host/provider, OSC 7577 resume: no contract; daemon restart kills sessions.
- Herdr app mod: hc views without `herdr.space`/`herdr.tab` labels do not show in herdr-app, and the mod API
  has no list picker (agy G8, Sol S12). It is a follow-up issue.
- hc templates and `agent-proxy install` commands: not needed for D1–D11. A template session would also lack
  the ID label.
- `herdr report-metadata` and `[[events]]`: display only.

## 5. Tests and proof

Unit tests (CI on Linux, macOS and Windows; host CLIs are faked through `runCmd`/`runOut`):
- **Scanner:** BEL and ST terminators; ST split between reads; a record over 256 bytes across reads; an
  unknown state is ignored and sets no authority; `error` maps to `blocked`.
- **Authority:** `source=osc` stays past 30 s of output; `lastOSC` is updated by a same-state `msg` change.
- **Snapshot:** a status change that races attach (the initial status carries the newest state, after the
  replay bytes); an OSC older than the replay tail is still in it; an old-style status without `source`
  is treated as heuristic.
- **Safe boundary:**
  - A long OSC or DCS that spans the replay and live output delays the synthetic OSC until the sequence
    ends.
  - A heuristic update that arrives during a split sequence is also delayed.
  - A status event is ordered with the bytes around it.
- **Scanner splits:** between `ESC` and `]`, and between `ESC` and `\`.
- **Stale snapshot:** an old snapshot is held while a newer child OSC 7501 is split across the replay and
  live output. The held OSC is dropped when the child's record completes.
- **Overflow:** the owner overflows while an input write is blocked. Output keeps draining.
- **Paths:** a relative `AGENTPROXY_SOCK` gives an absolute `--sock` in viewer argv.
- **Old daemon:** `herdr-open` falls back when `open` returns 404.
- **Reporter:** never `unknown`; `REX_BLOCK` enables OSC; no OSC on live `source=osc`; snapshot raw replay;
  herdr seq strictly increasing across report and release; every report carries the resume command; release
  on exit and on detach.
- **IDs:** attach by name gives a reporter bound to the ID. After `rm rev` + new `rev`, `attach <old id>`
  fails. An ID-shaped name is rejected.
- **Names:** a valid/invalid table; a 40-character base name spawned twice gives two distinct names of at
  most 32 characters; `.tool` → `tool-1`, `_` → `s-1`.
- **Size:**
  - A attaches, then B attaches: B owns.
  - A types: A's size is applied before its bytes.
  - A non-owner that resizes, then types, gets its new size.
  - A passive client that types gets no ownership.
  - A non-owner's CPR or focus reply does not take ownership.
  - The owner disconnects or overflows: ownership falls back.
  - A concurrent handoff and resize leave the size of the final owner.
  - Two concurrent typists: each one's bytes are written at its own size.
- **open:**
  - hc: a labeled live terminal gives `exists` with no `hc run`.
  - hc: a name clash gives `<name20>-<id>`, and a second `open` gives `exists`.
  - hc: the `hc run` argv carries `--rm --no-parent --outlive-parent --cwd --label --` and `attach --viewer --sock`.
  - hc: a conflict on both names gives a retry with `ap-<id>`.
  - Rex: an existing block label gives focus, not a new window.
  - Rex: a same-name window with another ID gives a new window.
  - Rex: a live match with focus=false gives `exists`; a dead match is closed and replaced; a starting
    match (no child, no exit) is kept.
  - Rex: a configured full session ID is accepted; the cwd is passed.
  - A mirror gets focus=false; a herdr-plugin spawn keeps focus.
  - An exited session is rejected.
  - `open` is refused on TCP and the uplink.
- **Lifecycle:** closing a viewer leaves the child running.

Live QA (macOS, real hc + Rex), with `cc-app --model sonnet` spawned under `--mirror hc,rex`:
- `hc get` shows the label and the status.
- Rex `program_status` on the viewer block shows the state.
- A keystroke in one host makes the size follow it.
- `open` twice gives `exists`/`focused`.
- After a kill, the hc terminal is gone and the Rex window is closed. Also check a nonzero exit and daemon loss.
- The Rex Lua actions work.

Windows QA (mike-win-laptop over SSH): hc mirror and `open --in hc` with `pwsh`.
