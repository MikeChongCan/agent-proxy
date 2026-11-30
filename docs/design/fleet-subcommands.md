# Design: fleet subcommands (profiles, accounts, machines, status, sync, carry)

Status: for implementation. One PR. Go standard library only. macOS, Linux, Windows.

Source of the ideas: the `fleet` repo (rockiestar/fleet). It has launchers and scripts with no daemon:
- `cc-lb` picks the Claude account with the most quota left.
- `cc-N`, `cc-api`, `ccr-agent` and `tg-agent` are launchers per account and per model gateway.
- `deploy.sh --check` copies files to machines over ssh.
- `/carry` hands a session over to a new one.

fleet-central already has the daemon, sessions and host views. This design brings those ideas in as
subcommands.

## 0. Command name

- The binary and command become `fleet-central` (Windows: `fleet-central.exe`). The release archives are
  `fleet-central_<os>_<arch>`.
- The installers also create `agent-proxy` and `agentproxy` (links on Unix, copies on Windows), so old
  commands, running daemons and herdr resume commands keep working.
- Viewer and resume commands use `fleet-central`. `attachCmdName` looks up `fleet-central` on PATH.
- These keep their old spelling (stable identifiers): `AGENTPROXY_*` env vars, `~/.agentproxy`, the
  hc label `agentproxy.session`, the Rex label `agentproxy:<id>`, the Rex session `agentproxy`, the
  Herdr space `agentproxy`, the Rex actions `agentproxy_*`, and the herdr plugin id.
- New config files live in `~/.agentproxy/` too.

## 1. `profile`: launch profiles

File: `~/.agentproxy/profiles.json` (optional). Built-in profiles exist even without the file:
`claude` (`["claude"]`), `codex` (`["codex"]`), `agy` (`["agy"]`), `shell` (the user's `$SHELL`, or
`cmd.exe` on Windows). A profile in the file with the same name replaces the built-in one.

```json
{
  "profiles": {
    "deepseek-claude": {
      "cmd": ["claude", "--disallowedTools", "WebSearch"],
      "env": { "ANTHROPIC_BASE_URL": "https://tg.example/v1", "ANTHROPIC_MODEL": "DeepSeek-V4.1-Flash" },
      "env_files": { "ANTHROPIC_AUTH_TOKEN": "~/.config/token-gate/key" },
      "unset": ["ANTHROPIC_API_KEY"],
      "config_dir": "~/.claude-azure",
      "mirror": "hc,rex"
    }
  }
}
```

- `cmd` (required) is the full argv. Permission flags such as `--dangerously-skip-permissions` are
  never added implicitly: they are present only if the profile's `cmd` has them.
- `env`: plain values. `env_files`: env var → file path. The **daemon** reads the file when it spawns,
  trims whitespace, and puts the value only in the child's environment. Values never appear in argv,
  logs, `ls`, `profile show` or API output. A missing or empty file fails the spawn with an error that
  names the file, not the value.
- `unset`: env vars removed from the child. `config_dir` sets `CLAUDE_CONFIG_DIR` (`~` is expanded).
  `mirror` is the default `--mirror` for this profile.
- Commands:
  - `profile ls [--json]`: name, source (`built-in` or `file`), cmd.
  - `profile show NAME [--json]`: the profile. Each `env_files` entry shows its path and whether the
    file exists, never its value.
- `spawn --profile P [--name N] [--account A] [--mirror M] [-- extra args]`: argv = profile cmd + extra
  args. Without `--profile`, the current behavior (`-- cmd args`) stays.
- The API gets `SpawnOpts.Profile`. The daemon resolves it from **its own** profiles file, so an API
  caller can only pick a configured profile. It can never name a file to read. The resolved session
  records `profile` in `SessionInfo` (shown in `ls`).
- `env_files` paths are absolute or start with `~` (`~\` on Windows); a relative path is an error.
- `unset` and the account decision apply to the final child env (after profile env, env_files and
  `--env`). Windows compares env names without case.
- An invalid profiles file is an error for `profile *` and `spawn --profile`. Other commands ignore it.
- `/v1/health` returns `{"ok","version","features":["profiles","account","unset"]}`. The CLI checks
  `features` before a spawn that uses profile, account or unset, and refuses on an older daemon
  ("the running daemon (vX) is too old for ...: restart it when its sessions are done"). It never
  restarts the daemon.

## 2. `account`: Claude account quota (port of `cc-lb`)

Accounts:
- `main` = `~/.claude`, with Keychain service `Claude Code-credentials`.
- Every existing directory `~/.claude-account<N>`, with service
  `Claude Code-credentials-<first 8 hex of sha256(abs dir path)>`.

Token:
- macOS: `security find-generic-password -s <service> -a <current user> -w`, then the same without `-a`.
  Exit code 36 means `locked`. The JSON field is `claudeAiOauth`.
- Other OSes: `<dir>/.credentials.json` → `claudeAiOauth`.
- `expiresAt` (ms) in the past means `expired`.

Usage:
- `GET https://api.anthropic.com/api/oauth/usage` with headers `Authorization: Bearer <token>`,
  `anthropic-beta: oauth-2025-04-20`, and an 8 s timeout. All accounts are probed in parallel.
- Remaining quota:
  - `five_hour.locked_reason` set → locked.
  - `seven_day.utilization >= 100` → week used up.
  - No `five_hour` but a `seven_day` → paced: day N (from `resets_at - 7d`) has a budget of
    `min(100, N*20)`, and remaining = budget − used.
  - Otherwise remaining = `100 − five_hour.utilization`.
  - A window with a null or missing `utilization`, or a paced week without a valid `resets_at`, is
    `unknown`: not usable, and the note says why.
  - The usage request does not follow redirects (a 3xx is a failed probe).
- The token is used only in that request. It is never printed or logged.

Commands:
- `account ls [--json]`: name, dir, remaining %, note. It shows skipped accounts and the reason
  (not logged in, expired, locked, used up, request failed).
- `account pick [--json]`: the usable account with the highest remaining %. Exit 1 if there is none.
- `spawn --account auto|main|<N>`: the **CLI** resolves the account. That is the user's process, which has
  Keychain access. It then sets `CLAUDE_CONFIG_DIR` in the spawn env (`main` removes it). `--account`
  wins over a profile's `config_dir`. `SessionInfo.account` records the name, and `ls` shows an
  `ACCOUNT` column.

## 3. `machine` + `--on HOST`

File: `~/.agentproxy/machines.json`:
`{"machines":[{"name":"pika","ssh":"pika"},{"name":"win","ssh":"mike-win-laptop","os":"windows"}]}`.

Commands:
- `machine add NAME [--ssh TARGET] [--os darwin|linux|windows]`. `--ssh` defaults to NAME. Without
  `--os`, it is detected once with `ssh TARGET fleet-central version --json`, which reports `os`.
- `machine ls [--json]`.
- `machine rm NAME`.

Remote calls:
- `--on` is a flag of fleet-central only: for `run`/`spawn` before the child command, for `send`
  before the text; never after `--`.
- A machine `bin` (and `AGENTPROXY_REMOTE_BIN`) must match a strict safe-path grammar (no spaces,
  quotes or shell characters, no leading `-`). It is checked in `machine add` and before every ssh use.
- The remote CLI is "missing" only when the remote shell says that the binary itself is not found.
  Other failures pass through.
- `--on NAME` runs a command on that machine: `ssh -o BatchMode=yes -o ConnectTimeout=10 TARGET
  fleet-central __exec`.
- The real argv goes as JSON on **stdin** (`{"argv":[...]}`). No shell quoting is needed, which matters
  most for Windows `cmd.exe`.
- `__exec` (hidden) runs the same binary with that argv. Its stdout, stderr and exit code pass through.
- `--on` works with: `spawn`, `ls`, `send`, `text`, `wait`, `kill`, `rm`, `open`, `profile ls`,
  `account ls|pick`, `version`.
- `attach --on NAME` runs `ssh -t TARGET fleet-central attach <id-or-name>`. Names are
  `[a-z0-9_-]` and IDs are hex, so they are safe to pass as words.
- If the remote `fleet-central` is missing, the error says: "fleet-central not found on <machine>: run
  fleet-central sync --on <machine>".

## 4. `status`

- `status [--all] [--json]`: one table with `MACHINE NAME STATUS SOURCE ACCOUNT CLIENTS AGE CMD`.
- Without `--all` it shows only this machine. With `--all` it adds every machine (`ls --json` via
  `--on`, in parallel, with a 15 s timeout each).
- Order: `blocked` first, then `working`, `idle`, `exited`.
- An unreachable machine is one row with STATUS `unreachable` and the error. Exit 0 unless every machine
  fails.

## 5. `sync`

- `sync [--check] [--on NAME] [--profiles]`: makes each machine (or one) run **this** release version.
- It reads the remote `fleet-central version --json`. On a version mismatch (and without `--check`), it
  runs the release installer on the remote at this exact version:
  - Unix: `sh -c 'set -e; t=$(mktemp); ...; curl -fsSL <raw>/install.sh -o "$t"; AGENTPROXY_VERSION=<v> sh "$t"'`.
    A failed download is an error.
  - Windows: `powershell -NoProfile -EncodedCommand <base64 UTF-16LE>`; the script sets
    `$env:AGENTPROXY_VERSION` and runs `irm <raw>/install.ps1 | iex`. Nothing is quoted for cmd.exe.
  - With a machine `bin`, both set `AGENTPROXY_INSTALL_DIR` to its folder.
  - A running Windows exe is renamed to `<name>.old` before the copy.
  - A release before the rename has `agent-proxy_*` archives: the installers fall back to them.
- It refuses a local `-dev` build with: "sync needs a release build (fleet-central version shows v…)".
- `--profiles` also copies `~/.agentproxy/profiles.json` over ssh stdin (`__write-profiles`, mode 0600).
  It never copies the files named in `env_files`. The report lists any that are missing on the remote.
- `--check` changes nothing. It prints one line per machine (`ok vX`, `drift vY`, `unreachable …`) and
  exits 1 on any drift or unreachable machine.
- `version --json` also has `"daemon"`: the version of the running daemon, or `""`. A daemon that is
  older than the binary is drift: `ok vX (daemon vY: restart needed)`, exit 1. sync never restarts it.

## 6. `carry`

- `carry NAME [--lines 400] [--profile P] [--account A] [--name NEW] [--kill-old]`.
- Steps:
  1. Take the plain-text tail of NAME (as `text --lines`).
  2. Check the name, the profile and the account first. Then write it to
     `~/.agentproxy/carry/<new-name>.md` (absolute, created exclusively, mode 0600; a name clash
     gives `<new-name>-2.md`) and send that path.
  3. Spawn a new session: the same profile or cmd as NAME, unless `--profile` or `--account` changes it.
  4. Wait until it is `idle` (max 60 s).
  5. Send one line, submitted: `Read <file>. It is the end of my previous session "<NAME>". Continue
     that work from there.`
- `--kill-old` kills NAME after the send succeeds.
- The result prints the new session's name and ID.

## 7. Out of scope

- Copying skills, agents or plugins to machines. That is fleet's job.
- Writing pi/omp configs. The herdr-agents mod.
- A network service between machines: ssh only.

## 8. Tests and proof

Unit tests (CI on Linux, macOS, Windows). Host programs are faked through the existing `runCmd`/`runOut`
seams, plus new seams for ssh, `security` and the usage URL.
- **profile:**
  - Built-ins exist; a file overrides one; an invalid file gives an error.
  - `env_files` values reach the child env and never appear in `ls`, `profile show`, argv or the log.
  - A missing key file gives an error that names the path.
  - `unset` and `config_dir` work; extra args are appended.
- **account:**
  - The paced math on days 1, 3 and 7.
  - Five-hour, locked and week-used-up cases.
  - Expired and locked tokens.
  - The Keychain service name hash (a known vector).
  - `pick` chooses the max and exits 1 when no account is usable.
  - `--account main` removes `CLAUDE_CONFIG_DIR`.
- **machine / --on:**
  - add, ls and rm on the file.
  - `__exec` round trip: argv with spaces and quotes survives.
  - The remote exit code passes through.
  - The missing-binary message.
- **status:** order, the unreachable row, and the JSON shape.
- **sync:** a dev build is refused; `--check` gives drift and exit 1; the installer command per OS
  carries the exact version; `--profiles` copies the file and never the key files.
- **carry:** file mode 0600; the new session gets the same profile; the sent line names the file;
  `--kill-old` kills only after the send.
- **rename:** `attachCmdName` uses `fleet-central`; the installers create both old names.

Live QA:
- This Mac:
  - `profile ls`; `account ls` (real Keychain; the output shows no tokens).
  - `spawn --profile claude --account auto` shows the account in `ls`.
  - `carry` from a shell session.
- `machine add pika` and `machine add mike-win-laptop --os windows`.
- `status --all`, `spawn --on mike-win-laptop --profile shell`, `text --on`, `kill --on`.
- `sync --check` (before and after the release is installed).
- Clean up every QA session and file. The user's running daemon and sessions must not be touched.
