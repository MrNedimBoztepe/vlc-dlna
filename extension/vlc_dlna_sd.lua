--[[
  VLC-DLNA: "DLNA media server" entry in the VLC sidebar (INTERNET section).

  * starts the server when VLC starts (can be switched off: setting start_with_vlc)
  * entries open the settings, status and library in the browser
  * shared folders open directly in VLC
  * the media library (videos, movies, series, watched, music, photos) shows up as folders
    you can expand; files play locally, not through DLNA

  Clicking an entry "plays" an address on the server. The server runs the action and
  returns an empty playlist.

  New or deleted files show up after a few seconds while the watcher interface
  vlc_dlna_watch.lua runs (see the end of main()).

  VLC loads no libraries when it reads this script, so all code lives in main().
]]

function descriptor()
  return { title = "DLNA media server" }
end

function main()
  local is_win = (os.getenv("OS") or ""):match("Windows") ~= nil
  local sep = is_win and "\\" or "/"
  local home = os.getenv("HOME") or os.getenv("USERPROFILE") or "."
  local app_dir = home .. sep .. ".vlc-dlna"
  local exe = app_dir .. sep .. (is_win and "vlc-dlna.exe" or "vlc-dlna")

  local function read_file(p)
    local f = io.open(p, "rb")
    if not f then return nil end
    local d = f:read("*a")
    f:close()
    return d
  end

  local cfg = read_file(app_dir .. sep .. "config.json") or ""
  local port = tonumber(cfg:match('"port"%s*:%s*(%d+)')) or 9050
  local start_with_vlc = not cfg:match('"start_with_vlc"%s*:%s*false')
  local base = "http://127.0.0.1:" .. port
  local icon = base .. "/icon/120.png"

  local function get(path)
    local ok, s = pcall(vlc.stream, base .. path)
    if not ok or not s then return nil end
    local out = {}
    while true do
      local d = s:read(65536)
      if not d or d == "" then break end
      out[#out + 1] = d
    end
    return table.concat(out)
  end

  local function wait()
    if is_win then os.execute("ping -n 2 127.0.0.1 >nul") else os.execute("sleep 0.5") end
  end

  local ping = get("/api/ping")
  local started = false
  if not ping and start_with_vlc and read_file(exe) then
    if is_win then
      os.execute('start "" /B "' .. exe .. '"')
    else
      os.execute("nohup '" .. exe:gsub("'", "'\\''") .. "' >/dev/null 2>&1 &")
    end
    for _ = 1, 16 do
      wait()
      ping = get("/api/ping")
      if ping then break end
    end
    started = ping ~= nil
    if started then
      cfg = read_file(app_dir .. sep .. "config.json") or cfg
    end
  end

  local token = ((read_file(app_dir .. sep .. "token") or ""):gsub("%s+", ""))

  local added = {}   -- everything that gets removed again on a rebuild

  local function item(title, path)
    added[#added + 1] = vlc.sd.add_item({ path = path, title = title, arturl = icon })
  end

  local function node(title)
    local n = vlc.sd.add_node({ title = title, arturl = icon })
    added[#added + 1] = n
    return n
  end

  local function uri_of(p)
    local ok, uri = pcall(vlc.strings.make_uri, p)
    return (ok and uri) or ("file://" .. p)
  end

  local function sub_node(parent, title)
    if parent.add_subnode then return parent:add_subnode({ title = title }) end
    return parent:add_node({ title = title })
  end

  -- media library as real folders: expanding plays nothing, files play locally
  local function build_library()
    local txt = get("/api/tree.txt") or ""
    if txt == "" then
      item("⚠ Library empty. Share not readable? Double-click for details", base .. "/vlc/open?page=status")
      return
    end
    local stack = {}
    for line in txt:gmatch("[^\n]+") do
      local kind, depth, rest = line:match("^(%u)\t(%d+)\t(.*)$")
      depth = tonumber(depth)
      if kind == "N" then
        local n
        if depth == 0 then
          n = node(rest)
        elseif stack[depth - 1] then
          n = sub_node(stack[depth - 1], rest)
        end
        stack[depth] = n
        for d = depth + 1, #stack do stack[d] = nil end
      elseif kind == "I" and depth and stack[depth - 1] then
        local title, path, dur = rest:match("^(.-)\t(.-)\t(%d+)$")
        if path then
          local it = { path = uri_of(path), title = title }
          if tonumber(dur) > 0 then it.duration = tonumber(dur) end
          stack[depth - 1]:add_subitem(it)
        end
      end
    end
  end

  local function build()
    if not ping then
      if not read_file(exe) then
        item("Server not installed. Run: vlc-dlna install", "vlc://nop")
      else
        item("Server not running. Start it in VLC > Extensions > DLNA media server", "vlc://nop")
      end
      return
    end
    build_library()
    local web = ping:match("(http://%S+)") or (base .. "/web")
    item("Status: running" .. (started and " (started with VLC)" or "") .. ", " .. web:gsub("/web$", ""),
         base .. "/vlc/open?page=status")
    item("Settings", base .. "/vlc/open?page=settings")
    item("Active streams and devices", base .. "/vlc/open?page=status")
    item("Media library in the browser (with delete)", base .. "/vlc/open?page=library")
    item("Manage shares and web streams", base .. "/vlc/open?page=shares")
    local shares = get("/api/shares.txt") or ""
    if shares ~= "" then
      local n = node("Shared folders")
      for p in shares:gmatch("[^\n]+") do
        n:add_subitem({ path = uri_of(p), title = p:match("([^/\\]+)[/\\]?$") or p })
      end
    end
    item("Restart server", base .. "/vlc/restart?token=" .. token)
  end

  build()

  -- Live refresh. On quit VLC waits until main() returns and cannot cancel the script.
  -- So the loop only runs while the watcher interface vlc_dlna_watch.lua writes its
  -- heartbeat: VLC stops interfaces before the sidebar, the heartbeat stops changing
  -- and the loop ends.
  local alive_file = app_dir .. sep .. "vlc-alive"
  local function beat() return read_file(alive_file) or "" end
  local last, still = beat(), 0
  local function watcher_alive()
    local b = beat()
    if b == last then still = still + 1 else still = 0 end
    last = b
    return still < 2
  end
  -- no watcher (not installed): no loop, otherwise VLC hangs on quit
  wait(); wait()
  if beat() == last then return end
  last = beat()

  local ver = ping and get("/api/tree.ver")
  local tick = 0
  while true do
    wait()
    if not watcher_alive() then return end
    tick = tick + 1
    if tick % 10 == 0 then  -- every ~5 s
      local p = get("/api/ping")
      local v = p and get("/api/tree.ver")
      if (ver == nil or ver == "") and v ~= "" then ver = v end  -- first version from the server
      if (p ~= nil) ~= (ping ~= nil) or (v and v ~= "" and v ~= ver) then
        ping, ver = p, v
        for _, it in ipairs(added) do
          if not pcall(vlc.sd.remove_item, it) then pcall(vlc.sd.remove_node, it) end
        end
        added = {}
        build()
      end
    end
  end
end
