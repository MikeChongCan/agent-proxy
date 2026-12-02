---
name: fleet-central
description: Start, watch and drive coding-agent CLIs (Claude Code, Codex, shells) in shared live terminals with fleet-central, so the same session shows in herdr, herdr-core (hc), Rex and the CLI. Use when the user says fleet-central, asks to start an agent session that shows in Rex or hc, or to send text to, wait for, or read another agent's terminal.
---

# fleet-central

`fleet-central` is a daemon that owns the PTY of each agent. Every frontend attaches to the
same session. Text typed in any frontend goes to the same agent.

## Start the daemon

```sh
fleet-central serve --daemon   # new sessions open in hc and in Rex (default --mirror hc,rex)
```

`--mirror` takes `none`, `herdr`, `hc`, `rex`, or a list like `hc,rex`. The default is
`hc,rex`. A spawn or run can override it with `--mirror` (`--mirror none` for no mirror).

- `run` inside an hc terminal, a Rex block or a herdr pane does not mirror into that same host.
- A mirror view does not take the PTY size until you type in it, or until no other
  (non-viewer) terminal is attached.
- A separate test daemon (own `AGENTPROXY_HOME`, `AGENTPROXY_LISTEN`) needs
  `AGENTPROXY_MIRROR=none`, or it opens windows in the real hc and Rex.
- For a test daemon, also unset `AGENTPROXY_SOCK` or set it to a path in the test home. Do this
  for the daemon start and for each later command: `AGENTPROXY_SOCK` overrides `AGENTPROXY_HOME`.

## Sessions

```sh
fleet-central spawn --name rev -- claude --model sonnet   # start in background (JSON out)
fleet-central ls                                          # NAME, STATUS, ACCOUNT, PROFILE, CLIENTS, CMD
fleet-central send rev --submit "review the diff"         # type text, then Enter
fleet-central send rev --keys esc                         # keys: enter esc tab up down ctrl+c shift+tab
fleet-central wait rev --until idle --timeout 15m         # use instead of sleep
fleet-central text rev --lines 40                         # plain-text tail of the screen
fleet-central attach rev                                  # take over this terminal; Ctrl-\ detaches
fleet-central kill rev; fleet-central rm rev
fleet-central open rev --in hc,rex                        # show it in hosts: created | exists | focused
```

## Fleet commands

```sh
fleet-central spawn --profile deepseek-claude --account auto --name ds   # profile + best Claude account
fleet-central profile ls | profile show NAME      # launch profiles (never shows key values)
fleet-central account ls | account pick           # quota left per Claude account
fleet-central status --all                        # blocked first, across machines
fleet-central ls --on pika; fleet-central text rev --on pika   # --on NAME runs it on a machine (ssh)
fleet-central machine add pika; fleet-central sync --check     # register machines; check their version
fleet-central carry rev --kill-old                # hand a session over to a fresh one
```

## Rules

- Use `wait --until idle` (or `attention`, which also returns on `blocked`) before you
  read the result. Do not poll with sleep.
- `text` strips escape codes. It is an approximation of the screen, not a render.
- Session names: 1-32 of `a-z 0-9 - _`, starting with a letter or digit, and not shaped
  like an ID (`s` + 10 hex digits). Commands take a name or an ID. In scripts, keep the
  `id` from `spawn` and use it: a name can be reused after `rm`.
- Status is `working`, `idle` or `blocked` (`ls --json` adds `source`). `source=heuristic`:
  `working` while output flows, `idle` after 1.5 s of silence. `source=osc`: the agent
  reports its own state with OSC 7501 (Claude Code does); then `blocked` means it waits
  for a person (a permission prompt, a question).
- Closing a host view (hc terminal, Rex window, herdr tab) only detaches. Only `kill`,
  `rm` or the program's exit ends a session.
- The PTY has the size of the view a person typed in last. Other views can look cut off
  until someone types in them.
- `open` works only from the same machine (unix socket). It is not on the HTTP API.
- The HTTP API on `127.0.0.1:7777` needs `Authorization: Bearer $(fleet-central token)`.
  Never print the token in shared output.
- Logs: `~/.agentproxy/agentproxy.log` (Windows: `%USERPROFILE%\.agentproxy\agentproxy.log`).
- Windows: same commands (`fleet-central.exe`). Use `cmd`, `pwsh` or `claude` as the command.
  `--mirror hc` works; `herdr` and `rex` need those tools on Windows. There is no stop
  command; stop the daemon with `taskkill /F /IM fleet-central.exe` (this ends its sessions).
- hc views also show in the Herdr desktop app (space `agentproxy`, one tab per session; `--herdr-space` changes or disables it).
