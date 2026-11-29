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
```

## Rules

- Use `wait --until idle` (or `attention`, which also returns on `blocked`) before you
  read the result. Do not poll with sleep.
- `text` strips escape codes. It is an approximation of the screen, not a render.
- Session names must not contain spaces or `/`, and must not start with `-`.
- Status is `working` while output flows and `idle` after 1.5 s of silence. `blocked`
  comes only from an agent that sends OSC 7501.
- The HTTP API on `127.0.0.1:7777` needs `Authorization: Bearer $(agentproxy token)`.
  Never print the token in shared output.
- Logs: `~/.agentproxy/agentproxy.log` (Windows: `%USERPROFILE%\.agentproxy\agentproxy.log`).
- Windows: same commands (`agentproxy.exe`). Use `cmd`, `pwsh` or `claude` as the command.
  `--mirror hc` works; `herdr` and `rex` need those tools on Windows. There is no stop
  command; stop the daemon with `taskkill /F /IM agentproxy.exe` (this ends its sessions).
