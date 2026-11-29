---
name: agentproxy
description: Start, watch and drive coding-agent CLIs (Claude Code, Codex, shells) in shared live terminals with agentproxy, so the same session shows in herdr, herdr-core (hc), Rex and the CLI. Use when the user says agentproxy, asks to start an agent session that shows in Rex or hc, or to send text to, wait for, or read another agent's terminal.
---

# agentproxy

`agentproxy` is a daemon that owns the PTY of each agent. Every frontend attaches to the
same session. Text typed in any frontend goes to the same agent.

## Start the daemon

```sh
agentproxy serve --daemon --mirror hc,rex   # new sessions open in hc and in Rex
```

`--mirror` takes `none`, `herdr`, `hc`, `rex`, or a list like `hc,rex`. A spawn can
override it with `--mirror`.

## Sessions

```sh
agentproxy spawn --name rev -- claude --model sonnet   # start in background (JSON out)
agentproxy ls                                          # NAME, STATUS, CLIENTS, CMD
agentproxy send rev --submit "review the diff"         # type text, then Enter
agentproxy send rev --keys esc                         # keys: enter esc tab up down ctrl+c shift+tab
agentproxy wait rev --until idle --timeout 15m         # use instead of sleep
agentproxy text rev --lines 40                         # plain-text tail of the screen
agentproxy attach rev                                  # take over this terminal; Ctrl-\ detaches
agentproxy kill rev; agentproxy rm rev
agentproxy open rev --in hc,rex                        # show it in hosts: created | exists | focused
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
- The HTTP API on `127.0.0.1:7777` needs `Authorization: Bearer $(agentproxy token)`.
  Never print the token in shared output.
- Logs: `~/.agentproxy/agentproxy.log` (Windows: `%USERPROFILE%\.agentproxy\agentproxy.log`).
- Windows: same commands (`agentproxy.exe`). Use `cmd`, `pwsh` or `claude` as the command.
  `--mirror hc` works; `herdr` and `rex` need those tools on Windows. There is no stop
  command; stop the daemon with `taskkill /F /IM agentproxy.exe` (this ends its sessions).
