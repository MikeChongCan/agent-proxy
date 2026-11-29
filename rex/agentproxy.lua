-- agentproxy actions for Rex.
--
-- Install: add this line to ~/.config/rex/init.lua, then run `rex config reload`:
--
--   dofile("/path/to/agentproxy/rex/agentproxy.lua")
--
-- Actions (run them from the Rex action list, a key binding, or `rex do NAME`):
--   agentproxy_open  pick a session, open it in Rex (`agentproxy open <id> --in rex`)
--   agentproxy_new   pick claude, codex or shell, start it (`agentproxy spawn --mirror rex`)
--   agentproxy_kill  pick a session, kill it (`agentproxy kill <id>`)
--
-- Each action also takes its choice as an argument, which skips the picker:
--   rex do agentproxy_open id=s1a2b3c4d5
--   rex do agentproxy_new agent=codex cwd=/path/to/repo
--   rex do agentproxy_kill id=s1a2b3c4d5
--
-- Rex runs programs with its own PATH. If it cannot find agentproxy, set
-- AGENTPROXY_BIN for the Rex server, or set agentproxy.bin after dofile:
--   local agentproxy = dofile("/path/to/agentproxy/rex/agentproxy.lua")
--   agentproxy.bin = "/Users/me/.local/bin/agentproxy"

local M = {}

-- nonempty returns v when it is a non-empty string, else nil. In Lua ""
-- is true, so `v or default` alone keeps an empty value.
local function nonempty(v)
  if type(v) == "string" and v ~= "" then
    return v
  end
  return nil
end

M.bin = nonempty(os.getenv("AGENTPROXY_BIN")) or "agentproxy"

-- run runs agentproxy with args and returns its stdout. It raises an error
-- with agentproxy's message when the command fails.
local function run(args)
  local argv = { M.bin }
  for _, a in ipairs(args) do
    argv[#argv + 1] = a
  end
  local r = rex.exec(argv)
  if r == nil then
    error("agentproxy: cannot run " .. M.bin .. " (set AGENTPROXY_BIN)", 0)
  end
  if not r.ok then
    local msg = nonempty(r.stderr) or nonempty(r.stdout) or ("exit code " .. tostring(r.code))
    error("agentproxy " .. args[1] .. ": " .. msg, 0)
  end
  return r.stdout
end

local function live_sessions()
  local list = rex.json.decode(run({ "ls", "--json" })) or {}
  local out = {}
  for _, s in ipairs(list) do
    if not s.exited then
      out[#out + 1] = s
    end
  end
  return out
end

-- pick shows a picker and returns the chosen item's id.
local function pick(title, items)
  local r = rex.ui.pick({ title = title, items = items })
  if type(r) == "table" then
    r = r[1] or r.id
  end
  if r == nil or r == "" then
    error("agentproxy: nothing picked", 0)
  end
  return r
end

local function pick_session(title)
  local list = live_sessions()
  if #list == 0 then
    error("agentproxy: no running sessions", 0)
  end
  local items = {}
  for _, s in ipairs(list) do
    items[#items + 1] = {
      id = s.id,
      title = s.name,
      subtitle = s.status,
      detail = table.concat(s.cmd or {}, " ") .. "  " .. (s.cwd or ""),
    }
  end
  return pick(title, items)
end

local agents = {
  claude = { "claude" },
  codex = { "codex" },
  shell = { os.getenv("SHELL") or "/bin/sh", "-l" },
}

rex.action({
  name = "agentproxy_open",
  title = "agentproxy: open session",
  description = "Pick an agentproxy session and open it in Rex.",
  args = { id = "string" },
  run = function(ctx, args)
    local id = nonempty(args and args.id) or pick_session("Open agentproxy session")
    return { result = run({ "open", id, "--in", "rex" }) }
  end,
})

rex.action({
  name = "agentproxy_new",
  title = "agentproxy: new session",
  description = "Start Claude Code, Codex or a shell in agentproxy and open it in Rex.",
  args = { agent = "string", cwd = "string" },
  run = function(ctx, args)
    local agent = nonempty(args and args.agent) or pick("New agentproxy session", {
      { id = "claude", title = "Claude Code" },
      { id = "codex", title = "Codex" },
      { id = "shell", title = "Shell" },
    })
    local cmd = agents[agent]
    if cmd == nil then
      error("agentproxy: unknown agent " .. agent .. " (use claude, codex or shell)", 0)
    end
    local spawn = { "spawn", "--mirror", "rex", "--origin", "rex",
      "--cwd", nonempty(args and args.cwd) or nonempty(os.getenv("HOME")) or "/", "--" }
    for _, a in ipairs(cmd) do
      spawn[#spawn + 1] = a
    end
    local info = rex.json.decode(run(spawn)) or {}
    return { id = info.id, name = info.name }
  end,
})

rex.action({
  name = "agentproxy_kill",
  title = "agentproxy: kill session",
  description = "Pick an agentproxy session and kill it.",
  args = { id = "string" },
  run = function(ctx, args)
    local id = nonempty(args and args.id) or pick_session("Kill agentproxy session")
    run({ "kill", id })
    return { killed = id }
  end,
})

return M
