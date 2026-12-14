--[[
  VLC-DLNA: DLNA/UPnP media server with full configuration inside VLC.
  macOS: menu VLC > Extensions > "DLNA media server"
  Windows/Linux: menu View > "DLNA media server"

  The server (vlc-dlna) runs as its own process because VLC Lua cannot do
  UDP multicast (SSDP). This extension starts, stops and configures it
  through its local HTTP API.

  IMPORTANT: when VLC scans the extension it provides no libraries (not even
  os, ipairs or package). So no code runs at the top of the script; everything
  happens in init() on activation.
]]

local is_win, sep, home, app_dir, exe, playlist_file
local dlg = nil
local w = {}            -- widgets of the current page (by name)
local page_widgets = {} -- all widgets of the current page (for removal)
local fields = {}       -- form fields of the current page
local cfg = {}          -- last loaded configuration (key -> string)
local current_page = "status"
local auto_sync = false
local share_paths, stream_ids, device_ips, web_urls = {}, {}, {}, {}
local status_label

function descriptor()
  return {
    title = "DLNA media server",
    version = "0.4.0",
    author = "VLC-DLNA",
    shortdesc = "DLNA media server",
    description = "Shares folders and the VLC playlist over DLNA/UPnP with TVs, consoles and other devices, "
               .. "with transcoding, subtitles, thumbnails, deleting and full configuration.",
    capabilities = { "input-listener" },
  }
end

local function init()
  is_win = (os.getenv("OS") or ""):match("Windows") ~= nil
  sep = is_win and "\\" or "/"
  home = os.getenv("HOME") or os.getenv("USERPROFILE") or "."
  app_dir = home .. sep .. ".vlc-dlna"
  exe = app_dir .. sep .. (is_win and "vlc-dlna.exe" or "vlc-dlna")
  playlist_file = app_dir .. sep .. "vlc_playlist.m3u"
end

-- ================================================================== Helpers

local function read_file(p)
  local f = io.open(p, "rb")
  if not f then return nil end
  local d = f:read("*a")
  f:close()
  return d
end

local function port()
  local c = read_file(app_dir .. sep .. "config.json") or ""
  return tonumber(c:match('"port"%s*:%s*(%d+)')) or 9050
end

local function token()
  return ((read_file(app_dir .. sep .. "token") or ""):gsub("%s+", ""))
end

local function urlencode(s)
  return (tostring(s):gsub("[^%w%-_%.~/]", function(c) return string.format("%%%02X", string.byte(c)) end))
end

local function api(path, write)
  local url = "http://127.0.0.1:" .. port() .. "/api/" .. path
  if write then
    url = url .. (url:find("?", 1, true) and "&" or "?") .. "token=" .. token()
  end
  local ok, s = pcall(vlc.stream, url)
  if not ok or not s then return nil end
  local out = {}
  while true do
    local d = s:read(65536)
    if not d or d == "" then break end
    out[#out + 1] = d
  end
  return table.concat(out)
end

local function lines(txt)
  local t = {}
  for line in (txt or ""):gmatch("[^\n]+") do t[#t + 1] = line end
  return t
end

local function split_tab(line)
  local t = {}
  for part in (line .. "\t"):gmatch("([^\t]*)\t") do t[#t + 1] = part end
  return t
end

local function shell_quote(s)
  if is_win then return '"' .. s .. '"' end
  return "'" .. s:gsub("'", "'\\''") .. "'"
end

local function uri_to_path(uri)
  if not uri or not uri:match("^file://") then return nil end
  local p = vlc.strings.decode_uri((uri:gsub("^file://", "")))
  if is_win then p = p:gsub("^/(%a:)", "%1"):gsub("/", "\\") end
  return p
end

local function dirname(p)
  return p:match("^(.*)[/\\][^/\\]*$") or p
end

local function sleep_ms(ms)
  vlc.misc.mwait(vlc.misc.mdate() + ms * 1000)
end

local last_msg
local function msg(text)
  last_msg = text
  if status_label then status_label:set_text(text) end
  vlc.msg.info("[DLNA] " .. text)
end

local function result_msg(r, ok_text)
  if not r then return msg("Server not reachable.") end
  if r:match("^OK") then return msg(ok_text or "Saved.") end
  msg((r:gsub("^ERROR ", "Error: ")))
end

-- ================================================================== Server

local function running()
  local r = api("ping")
  return r and r:match("^OK") ~= nil, r
end

local function wait_running(want, tries)
  for _ = 1, tries or 24 do
    sleep_ms(250)
    if (running() == true) == want then return true end
  end
  return false
end

local function start_server()
  if running() then msg("Server is already running.") return true end
  if not read_file(exe) then
    msg("vlc-dlna is missing in " .. app_dir .. ". Please run: vlc-dlna install")
    return false
  end
  local cmd
  if is_win then
    cmd = 'start "" /B ' .. shell_quote(exe)
  else
    cmd = "nohup " .. shell_quote(exe) .. " >/dev/null 2>&1 &"
  end
  os.execute(cmd)
  if wait_running(true) then msg("Server started.") return true end
  msg("Server does not start, see " .. app_dir .. sep .. "server.log")
  return false
end

local function stop_server()
  if api("shutdown", true) then
    wait_running(false, 12)
    msg("Server stopped.")
  else
    msg("Server was not running.")
  end
end

local function restart_server()
  if not api("restart", true) then return start_server() end
  sleep_ms(800)
  if wait_running(true, 40) then msg("Server restarted.") else msg("Restart failed, see server.log") end
end

local function load_config()
  cfg = {}
  local txt = api("config.txt")
  if not txt then return false end
  for _, line in ipairs(lines(txt)) do
    local k, v = line:match("^([^=]+)=(.*)$")
    if k then cfg[k] = v end
  end
  return true
end

-- ================================================================== Page building

local function add(widget)
  page_widgets[#page_widgets + 1] = widget
  return widget
end

local function clear_page()
  for _, wd in ipairs(page_widgets) do dlg:del_widget(wd) end
  page_widgets, w, fields = {}, {}, {}
end

local function heading(text, row)
  add(dlg:add_label("<b>" .. text .. "</b>", 1, row, 7, 1))
end

local function label(text, row)
  add(dlg:add_label(text, 1, row, 2, 1))
end

local function hint(text, row)
  add(dlg:add_label("<i>" .. text .. "</i>", 1, row, 7, 1))
end

local function text_field(key, text, row)
  label(text, row)
  fields[key] = { kind = "text", widget = add(dlg:add_text_input(cfg[key] or "", 3, row, 5, 1)) }
end

local function check_field(key, text, row)
  fields[key] = { kind = "check", widget = add(dlg:add_check_box(text, cfg[key] == "1", 1, row, 7, 1)) }
end

-- options: { {value, label}, ... }; the current value goes in first (= selected)
local function choice_field(key, text, row, options, current)
  label(text, row)
  local d = add(dlg:add_dropdown(3, row, 5, 1))
  local ids, n = {}, 0
  current = current or cfg[key]
  for pass = 1, 2 do
    for _, o in ipairs(options) do
      if (pass == 1) == (o[1] == current) then
        n = n + 1
        d:add_value(o[2], n)
        ids[n] = o[1]
      end
    end
  end
  fields[key] = { kind = "choice", widget = d, ids = ids }
end

local function field_value(f)
  if f.kind == "text" then return f.widget:get_text() end
  if f.kind == "check" then return f.widget:get_checked() and "1" or "0" end
  if f.kind == "choice" then return f.ids[f.widget:get_value()] or f.ids[1] end
end

-- saves all changed fields of the page
local function save_fields()
  local parts, changed = {}, 0
  for key, f in pairs(fields) do
    local v = field_value(f)
    if key == "_resolution" then
      local wd, ht = v:match("^(%d+)x(%d+)$")
      if wd and (wd ~= cfg["transcode.max_width"] or ht ~= cfg["transcode.max_height"]) then
        parts[#parts + 1] = "transcode.max_width=" .. wd .. "&transcode.max_height=" .. ht
        changed = changed + 1
      end
    elseif key == "_autostart" then
      if v ~= cfg.autostart then
        result_msg(api("autostart?enable=" .. v, true), v == "1" and "Autostart on." or "Autostart off.")
      end
    elseif v ~= nil and v ~= cfg[key] then
      parts[#parts + 1] = urlencode(key) .. "=" .. urlencode(v)
      changed = changed + 1
    end
  end
  if changed == 0 then
    load_config()
    return msg("No changes.")
  end
  local r = api("config/set?" .. table.concat(parts, "&"), true)
  if r and r:match("^OK RESTART") then
    msg("Saved. Restarting the server ...")
    restart_server()
  else
    result_msg(r, "Saved (" .. changed .. " change" .. (changed == 1 and "" or "s") .. ").")
  end
  load_config()
end

local function save_button(row)
  add(dlg:add_button("Save", save_fields, 6, row, 2, 1))
end

local function need_server(row)
  if running() then return true end
  hint("The server is not running. Start it first to change settings.", row)
  add(dlg:add_button("Start server", function() if start_server() then SHOW_PAGE(current_page) end end, 1, row + 1, 2, 1))
  return false
end

-- ================================================================== Pages

local pages = {}

function pages.status()
  local ok, info = running()
  heading("Server", 2)
  add(dlg:add_label(ok and ("[on] Running: " .. (info:gsub("^OK ", ""))) or "[off] Stopped", 1, 3, 7, 1))
  add(dlg:add_button("Start", function() start_server(); SHOW_PAGE("status") end, 1, 4, 1, 1))
  add(dlg:add_button("Stop", function() stop_server(); SHOW_PAGE("status") end, 2, 4, 1, 1))
  add(dlg:add_button("Restart", function() restart_server(); SHOW_PAGE("status") end, 3, 4, 1, 1))
  add(dlg:add_button("Web interface", function()
    local url = "http://127.0.0.1:" .. port() .. "/web"
    if is_win then os.execute('start "" "' .. url .. '"')
    elseif io.open("/usr/bin/open", "r") then os.execute("open " .. shell_quote(url))
    else os.execute("xdg-open " .. shell_quote(url) .. " &") end
  end, 4, 4, 2, 1))

  heading("Playing now", 5)
  w.streams = add(dlg:add_list(1, 6, 7, 1))
  stream_ids = {}
  for i, line in ipairs(lines(ok and api("streams.txt") or "")) do
    local p = split_tab(line)
    stream_ids[i] = p[1]
    w.streams:add_value(p[2] .. "  ->  " .. p[3] .. " (" .. p[4] .. ", " .. p[5] .. ", " .. p[6] .. " MB)", i)
  end
  add(dlg:add_button("Stop stream", function()
    for idx, _ in pairs(w.streams:get_selection() or {}) do
      if stream_ids[idx] then api("stream/stop?id=" .. stream_ids[idx], true) end
    end
    SHOW_PAGE("status")
  end, 1, 7, 2, 1))
  add(dlg:add_button("Refresh", function() SHOW_PAGE("status") end, 3, 7, 2, 1))

  heading("VLC playlist", 8)
  add(dlg:add_button("Share now", function()
    if running() or start_server() then EXPORT_PLAYLIST(false) end
  end, 1, 9, 2, 1))
  w.sync = add(dlg:add_check_box("Keep in sync automatically", auto_sync, 3, 9, 5, 1))

  heading("Current file", 10)
  w.confirm = add(dlg:add_check_box("Confirm delete", false, 1, 11, 2, 1))
  add(dlg:add_button("Delete current file from the server", function() DELETE_CURRENT() end, 3, 11, 5, 1))
  return 11
end

function pages.shares()
  heading("Shared folders", 2)
  if not need_server(3) then return 4 end
  w.shares = add(dlg:add_list(1, 3, 7, 1))
  share_paths = {}
  for i, line in ipairs(lines(api("shares.txt"))) do
    share_paths[i] = line
    w.shares:add_value(line, i)
  end
  label("Folder path:", 4)
  w.path = add(dlg:add_text_input("", 3, 4, 3, 1))
  add(dlg:add_button("Add", function()
    local p = w.path:get_text()
    if p == "" then return msg("Please enter a folder path.") end
    result_msg(api("share/add?path=" .. urlencode(p), true), "Shared: " .. p)
    SHOW_PAGE("shares")
  end, 6, 4, 2, 1))
  add(dlg:add_button("Folder of the current file", function()
    local item = vlc.input.item()
    local p = item and uri_to_path(item:uri())
    if not p then return msg("No local file is playing.") end
    result_msg(api("share/add?path=" .. urlencode(dirname(p)), true), "Shared: " .. dirname(p))
    SHOW_PAGE("shares")
  end, 1, 5, 3, 1))
  add(dlg:add_button("Remove selected", function()
    for idx, _ in pairs(w.shares:get_selection() or {}) do
      if share_paths[idx] then api("share/remove?path=" .. urlencode(share_paths[idx]), true) end
    end
    msg("Share removed (the files stay).")
    SHOW_PAGE("shares")
  end, 4, 5, 2, 1))
  hint("Tip: drag a folder from Finder or Explorer into the text field to insert its path.", 6)
  return 6
end

function pages.general()
  heading("General", 2)
  if not need_server(3) then return 4 end
  text_field("name", "Server name:", 3)
  text_field("port", "HTTP port:", 4)
  text_field("bind_ip", "Network IP (empty = automatic):", 5)
  text_field("vlc_path", "Path to VLC (empty = automatic):", 6)
  hint("VLC found: " .. ((cfg.vlc_found ~= "" and cfg.vlc_found) or "none!"), 7)
  heading("Display on devices", 8)
  check_field("hide_extensions", "Hide file extensions", 9)
  check_field("show_transcode_folder", "Show the '#--TRANSCODE--#' folder", 10)
  check_field("show_recent", "Show 'Recently added'", 11)
  text_field("recent_count", "Number of 'Recently added':", 12)
  heading("Thumbnails", 13)
  check_field("thumbnails", "Create thumbnails", 14)
  text_field("thumbnail_seek", "Picture at second:", 15)
  text_field("thumbnail_workers", "Parallel thumbnail jobs (1-8):", 16)
  heading("System", 17)
  fields._autostart = { kind = "check",
    widget = add(dlg:add_check_box("Start the server when you log in", cfg.autostart == "1", 1, 18, 7, 1)) }
  hint("Changing the port, IP or thumbnail jobs restarts the server automatically.", 19)
  save_button(20)
  return 20
end

function pages.transcode()
  heading("Video (for devices that cannot play a format)", 2)
  if not need_server(3) then return 4 end
  local res = (cfg["transcode.max_width"] or "1920") .. "x" .. (cfg["transcode.max_height"] or "1080")
  choice_field("_resolution", "Max. resolution:", 3, {
    { "3840x2160", "4K (2160p)" }, { "1920x1080", "Full HD (1080p)" }, { "1280x720", "HD (720p)" },
    { "1024x576", "SD (576p)" }, { "854x480", "480p (slow Wi-Fi)" } }, res)
  text_field("transcode.video_bitrate", "Video bitrate (kbit/s):", 4)
  choice_field("transcode.x264_preset", "Encoder speed:", 5, {
    { "ultrafast", "ultrafast: little CPU, bigger files" }, { "superfast", "superfast" },
    { "veryfast", "veryfast: recommended" }, { "faster", "faster" }, { "fast", "fast" },
    { "medium", "medium: best quality, much CPU" } })
  heading("Audio", 6)
  choice_field("transcode.audio_codec", "Audio codec in videos:", 7, {
    { "a52", "AC-3 / Dolby Digital (recommended)" }, { "mp4a", "AAC" }, { "mpga", "MPEG Audio (MP2)" } })
  text_field("transcode.audio_bitrate", "Audio bitrate (kbit/s):", 8)
  text_field("transcode.audio_only_bitrate", "Music to MP3 bitrate (kbit/s):", 9)
  hint("Rough video bitrates: 4K 25000 | 1080p 8000 | 720p 4000 | 480p 1500", 10)
  choice_field("transcode_engine", "Convert with:", 11, {
    { "auto", "Automatic (ffmpeg, otherwise VLC)" }, { "ffmpeg", "ffmpeg" }, { "vlc", "VLC" } })
  check_field("hw_accel", "Use the graphics chip for converting (VideoToolbox, ffmpeg only)", 12)
  text_field("ffmpeg_path", "Path to ffmpeg:", 13)
  heading("Languages", 14)
  text_field("audio_languages", "Preferred audio languages:", 15)
  text_field("subtitle_languages", "Preferred subtitles:", 16)
  choice_field("subtitle_mode", "Subtitles:", 17, {
    { "auto", "Automatic (only for a foreign audio language)" }, { "always", "Always" },
    { "forced", "Forced only" }, { "off", "Off" } })
  check_field("language_transcode", "Convert if needed to get the preferred audio track (picture is copied)", 18)
  hint("Languages as codes, order matters: eng, deu, tur ...", 19)
  save_button(20)
  return 20
end

function pages.library()
  heading("Media library", 2)
  if not need_server(3) then return 4 end
  local m = {}
  for _, line in ipairs(lines(api("meta.txt") or "")) do
    local k, v = line:match("^([^=]+)=(.*)$")
    if k then m[k] = v end
  end
  check_field("show_media_library", "Show the 'Media library' folder (movies, series, music, photos)", 3)
  check_field("mark_watched", "Mark watched videos with a check mark", 4)
  check_field("show_resume", "Show 'Resume from ...' before started videos", 5)
  text_field("watched_threshold", "Watched from (percent):", 6)
  check_field("show_music_library", "Music by artist, album and genre", 7)
  check_field("music_tag_titles", "Music titles from the tags instead of the file name", 8)
  add(dlg:add_label(string.format("Contents: %s movies | %s series | %s videos | %s music | %s photos | %s watched",
    m.movies or "?", m.series or "?", m.videos or "?", m.music or "?", m.photos or "?", m.watched or "?"), 1, 9, 7, 1))
  heading("Metadata (duration, resolution, codecs, tags)", 10)
  choice_field("metadata_source", "Source:", 11, {
    { "auto", "Automatic (ffprobe, mediainfo, Finder, built-in)" }, { "ffprobe", "ffprobe only" },
    { "mediainfo", "mediainfo only" }, { "spotlight", "Finder/Spotlight only" },
    { "builtin", "built-in MKV/MP4 reader only" }, { "off", "off" } })
  text_field("ffprobe_path", "Path to ffprobe:", 12)
  text_field("mediainfo_path", "Path to mediainfo:", 13)
  check_field("smart_transcode", "Decide by codec (convert only the audio when the picture fits)", 14)
  add(dlg:add_label("ffprobe: " .. ((m.ffprobe or "") ~= "" and m.ffprobe or "not installed") ..
    " | mediainfo: " .. ((m.mediainfo or "") ~= "" and m.mediainfo or "not installed") ..
    " | Finder: " .. (m.spotlight == "1" and "yes" or "no"), 1, 15, 7, 1))
  add(dlg:add_label("Read: " .. (m.indexed or "0") .. " files, in progress: " .. (m.pending or "0") ..
    " | sources: " .. (m.by_source or "-"), 1, 16, 7, 1))
  hint("Tip: brew install ffmpeg mediainfo  gives the most exact data.", 17)
  add(dlg:add_button("Read new files", function()
    result_msg(api("meta/rescan?force=0", true), "Reading started.") SHOW_PAGE("library") end, 1, 18, 2, 1))
  add(dlg:add_button("Read everything again", function()
    result_msg(api("meta/rescan?force=1", true), "Reading everything again.") SHOW_PAGE("library") end, 3, 18, 2, 1))
  save_button(18)
  return 18
end

function pages.delete()
  heading("Deleting", 2)
  if not need_server(3) then return 4 end
  check_field("allow_delete", "Allow deleting files", 3)
  check_field("delete_via_upnp", "Allow deleting from DLNA devices and apps (e.g. BubbleUPnP, Kodi)", 4)
  choice_field("delete_mode", "Deleted files:", 5, {
    { "trash", "move to trash" }, { "permanent", "delete for good" } })
  check_field("delete_sidecars", "Also delete matching subtitles", 6)
  heading("Security", 7)
  check_field("web_lan_access", "Web interface reachable on the home network (browse and delete from a phone)", 8)
  hint("Careful: with these options every device on the home network can delete files.", 9)
  hint("Switch them off on other or public networks.", 10)
  save_button(11)
  return 11
end

function pages.devices()
  heading("Detected devices", 2)
  if not need_server(3) then return 4 end
  w.devices = add(dlg:add_list(1, 3, 7, 1))
  device_ips = {}
  for i, line in ipairs(lines(api("devices.txt"))) do
    local p = split_tab(line)
    device_ips[i] = p[1]
    w.devices:add_value(p[1] .. "  -  " .. p[2] .. (p[3] == "1" and "  [fixed]" or "  [automatic]")
                        .. (p[4] ~= "" and ("  |  " .. p[4]:sub(1, 60)) or ""), i)
  end
  local opts = { { "", "Detect automatically" } }
  for _, name in ipairs(lines(api("profiles.txt"))) do opts[#opts + 1] = { name, name } end
  choice_field("_profile", "Profile:", 4, opts, "")
  label("or IP by hand:", 5)
  w.ip = add(dlg:add_text_input("", 3, 5, 3, 1))
  add(dlg:add_button("Assign profile", function()
    local prof = field_value(fields._profile)
    local targets = {}
    for idx, _ in pairs(w.devices:get_selection() or {}) do targets[#targets + 1] = device_ips[idx] end
    if w.ip:get_text() ~= "" then targets[#targets + 1] = w.ip:get_text() end
    if #targets == 0 then return msg("Please select a device or enter an IP.") end
    for _, ip in ipairs(targets) do
      result_msg(api("device/profile?ip=" .. urlencode(ip) .. "&profile=" .. urlencode(prof), true),
                 ip .. ": " .. (prof == "" and "automatic detection" or prof))
    end
    SHOW_PAGE("devices")
  end, 6, 5, 2, 1))
  hint("Devices show up here once they have contacted the server.", 6)
  hint("If a device is detected wrongly, assign the right profile here.", 7)
  return 7
end

function pages.webstreams()
  heading("Web streams (internet radio, IPTV ...)", 2)
  if not need_server(3) then return 4 end
  w.ws = add(dlg:add_list(1, 3, 7, 1))
  web_urls = {}
  for i, line in ipairs(lines(api("webstreams.txt"))) do
    local p = split_tab(line)
    web_urls[i] = p[2]
    w.ws:add_value(p[1] .. "  -  " .. p[2], i)
  end
  label("Title:", 4)
  w.title = add(dlg:add_text_input("", 3, 4, 5, 1))
  label("URL:", 5)
  w.url = add(dlg:add_text_input("", 3, 5, 5, 1))
  add(dlg:add_button("Add", function()
    result_msg(api("webstream/add?title=" .. urlencode(w.title:get_text()) .. "&url=" .. urlencode(w.url:get_text()), true),
               "Stream added.")
    SHOW_PAGE("webstreams")
  end, 1, 6, 2, 1))
  add(dlg:add_button("Remove selected", function()
    for idx, _ in pairs(w.ws:get_selection() or {}) do
      if web_urls[idx] then api("webstream/remove?url=" .. urlencode(web_urls[idx]), true) end
    end
    SHOW_PAGE("webstreams")
  end, 3, 6, 2, 1))
  add(dlg:add_button("Use the current VLC stream", function()
    local item = vlc.input.item()
    local uri = item and item:uri()
    if not uri or uri:match("^file://") then return msg("VLC is not playing a network stream.") end
    w.url:set_text(uri)
    w.title:set_text(item:name() or "")
  end, 5, 6, 3, 1))
  return 6
end

-- ------------------------------------------------------------ Browser
-- Own folder browser: in VLC's sidebar a double-click on a folder always starts
-- playback. Here "Open" only navigates and playing needs "Play".
local browse_id, browse_rows, browse_trail, browse_title = "0", {}, {}, "Overview"

local function play_name(label)
  return (label:gsub("%s+%[[^%]]*%]$", ""):gsub("^◐ ", ""))
end

local function fill_browser(id, title_trail)
  local txt = api("browse.txt?id=" .. urlencode(id))
  if not txt or txt:match("^ERROR") then
    msg("Folder not available" .. (txt and (": " .. txt:gsub("^ERROR ", "")) or " (server not running?)"))
    if id ~= "0" then return fill_browser("0", {}) end
    return
  end
  local ls = lines(txt)
  local head = split_tab(ls[1] or "")
  browse_id = head[1] or id
  browse_trail = title_trail or browse_trail
  browse_rows = {}
  w.list:clear()
  if #browse_trail > 0 then
    local names = {}
    for _, t in ipairs(browse_trail) do names[#names + 1] = t.title end
    names[#names + 1] = head[2] or ""
    browse_rows[1] = { kind = "U", label = "⬆  " .. table.concat(names, "  ›  ") .. "   (" .. (#ls - 1) .. ")" }
    w.list:add_value(browse_rows[1].label, 1)
  end
  for i = 2, #ls do
    local r = split_tab(ls[i])
    local row = { kind = r[1], id = r[2], label = r[3] or "", path = r[4] or "", url = r[5] or "", start = r[6] or "" }
    browse_rows[#browse_rows + 1] = row
    w.list:add_value(row.label, #browse_rows)
  end
  browse_title = (browse_id == "0") and "Overview" or (head[2] or "")
end

local function browse_up()
  if #browse_trail == 0 then return end
  local trail = {}
  for i = 1, #browse_trail - 1 do trail[i] = browse_trail[i] end
  fill_browser(browse_trail[#browse_trail].id, trail)
end

local function browse_into(row)
  local trail = {}
  for i, t in ipairs(browse_trail) do trail[i] = t end
  trail[#trail + 1] = { id = browse_id, title = browse_title }
  fill_browser(row.id, trail)
end

local function selected_rows()
  local idx = {}
  for i, _ in pairs(w.list:get_selection() or {}) do idx[#idx + 1] = i end
  table.sort(idx)
  local out = {}
  for _, i in ipairs(idx) do if browse_rows[i] then out[#out + 1] = browse_rows[i] end end
  return out
end

local function file_uri(p)
  if vlc.strings and vlc.strings.make_uri then
    local ok, u = pcall(vlc.strings.make_uri, p)
    if ok and u then return u end
  end
  return "file://" .. urlencode(p)
end

local function play_rows(rows, enqueue)
  local items = {}
  for _, r in ipairs(rows) do
    if r.kind == "F" then
      local it = { path = (r.path ~= "") and file_uri(r.path) or r.url, name = play_name(r.label) }
      if r.start ~= "" then it.options = { "start-time=" .. r.start } end
      items[#items + 1] = it
    end
  end
  if #items == 0 then return msg("No file selected.") end
  if enqueue then vlc.playlist.enqueue(items) else vlc.playlist.add(items) end
  msg((enqueue and "Queued: " or "Playing: ") .. #items .. (#items == 1 and " file" or " files"))
end

local function browse_open()
  local rows = selected_rows()
  if #rows == 0 then return msg("Please select an entry.") end
  local r = rows[1]
  if r.kind == "U" then return browse_up() end
  if r.kind == "D" then return browse_into(r) end
  play_rows(rows, false)
end

local function browse_watch(played)
  local n = 0
  for _, r in ipairs(selected_rows()) do
    if r.kind == "F" and r.start == "" then
      if (api("watch?id=" .. urlencode(r.id) .. "&played=" .. (played and 1 or 0), true) or ""):match("^OK") then n = n + 1 end
    end
  end
  fill_browser(browse_id)
  msg(n .. " marked as " .. (played and "watched." or "not watched."))
end

local function browse_delete()
  if not w.confirm:get_checked() then return msg("To delete, tick 'Confirm delete' first.") end
  local cur = vlc.input.item()
  local cur_path = cur and uri_to_path(cur:uri())
  local ok, last = 0, ""
  for _, r in ipairs(selected_rows()) do
    if r.kind == "F" and r.path ~= "" and r.start == "" then
      local playing = cur_path == r.path
      -- Windows locks open files; on macOS/Linux stop only after a successful delete
      if playing and is_win then vlc.playlist.stop() end
      last = api("delete?id=" .. urlencode(r.id), true) or "ERROR Server not reachable"
      if last:match("^OK") then
        ok = ok + 1
        if playing then
          local id = vlc.playlist.current()
          vlc.playlist.stop()
          if id then pcall(vlc.playlist.delete, id) end
        end
      end
    end
  end
  w.confirm:set_checked(false)
  fill_browser(browse_id)
  if ok > 0 then msg(ok .. (ok == 1 and " file deleted." or " files deleted."))
  else msg(last ~= "" and (last:gsub("^ERROR ", "Error: ")) or "No deletable file selected.") end
end

function pages.browse()
  if not need_server(2) then return 3 end
  w.list = add(dlg:add_list(1, 2, 7, 1))
  add(dlg:add_button("Open / Play", browse_open, 1, 3, 1, 1))
  add(dlg:add_button("⬆ Back", browse_up, 2, 3, 1, 1))
  add(dlg:add_button("Add to playlist", function() play_rows(selected_rows(), true) end, 3, 3, 1, 1))
  add(dlg:add_button("Play folder", function()
    local all = {}
    for _, r in ipairs(browse_rows) do if r.kind == "F" and r.start == "" then all[#all + 1] = r end end
    play_rows(all, false)
  end, 4, 3, 1, 1))
  add(dlg:add_button("Watched", function() browse_watch(true) end, 5, 3, 1, 1))
  add(dlg:add_button("Unwatched", function() browse_watch(false) end, 6, 3, 1, 1))
  add(dlg:add_button("Refresh", function() fill_browser(browse_id) end, 7, 3, 1, 1))
  w.confirm = add(dlg:add_check_box("Confirm delete", false, 1, 4, 2, 1))
  add(dlg:add_button("Delete selected from disk", browse_delete, 3, 4, 3, 1))
  hint("Select a folder and press Open; nothing starts on its own here. Select several with Cmd or Shift.", 5)
  fill_browser(browse_id)
  return 5
end

-- ================================================================== Actions

function EXPORT_PLAYLIST(quiet)
  local pl = vlc.playlist.get("playlist", false)
  local out = { "#EXTM3U" }
  local function walk(node)
    if node.children then
      for _, c in ipairs(node.children) do walk(c) end
    elseif node.path then
      local dur = node.duration and node.duration > 0 and math.floor(node.duration) or -1
      out[#out + 1] = "#EXTINF:" .. dur .. "," .. (node.name or node.path)
      out[#out + 1] = node.path
    end
  end
  if pl then walk(pl) end
  local f = io.open(playlist_file, "wb")
  if not f then return msg("Cannot write " .. playlist_file) end
  f:write(table.concat(out, "\n") .. "\n")
  f:close()
  api("reload", true)
  if not quiet then msg("Playlist shared (" .. ((#out - 1) / 2) .. " entries).") end
end

function DELETE_CURRENT()
  local item = vlc.input.item()
  local p = item and uri_to_path(item:uri())
  if not p then return msg("No local file is playing.") end
  if not w.confirm or not w.confirm:get_checked() then
    return msg("To delete, tick 'Confirm delete' first.")
  end
  local id = vlc.playlist.current()
  if is_win then vlc.playlist.stop() end  -- Windows locks open files
  local r = api("delete?path=" .. urlencode(p), true) or "ERROR Server not reachable"
  if r:match("^OK") and id then
    vlc.playlist.stop()
    pcall(vlc.playlist.delete, id)
    vlc.playlist.next()
  end
  w.confirm:set_checked(false)
  msg((r:gsub("^OK ", ""):gsub("^ERROR ", "Error: ")))
end

-- ================================================================== Dialog

local NAV = {
  { "browse", "Browse" }, { "status", "Status" }, { "shares", "Shares" }, { "general", "General" },
  { "transcode", "Transcoding" }, { "library", "Library" }, { "delete", "Deleting & security" },
  { "devices", "Devices" }, { "webstreams", "Web streams" },
}

-- Every page gets a freshly built dialog: on macOS VLC does not shrink the
-- window again after widgets are removed.
function SHOW_PAGE(name)
  if w.sync then auto_sync = w.sync:get_checked() end
  current_page = name
  if dlg then dlg:delete() end
  page_widgets, w, fields = {}, {}, {}
  dlg = vlc.dialog("DLNA media server")
  for i, n in ipairs(NAV) do
    dlg:add_button(n[2], function() SHOW_PAGE(n[1]) end, i, 1, 1, 1)
  end
  if name ~= "status" then load_config() end
  local last_row = pages[name]() or 12
  -- status line right below the content (macOS reserves space for every grid row up to the highest)
  status_label = dlg:add_label(last_msg or "", 1, last_row + 1, 7, 1)
  dlg:show()
end

local function build()
  SHOW_PAGE(running() and "browse" or "status")
end

function activate()
  init()
  build()
end

function deactivate()
  if dlg then dlg:delete() end
  dlg, w, page_widgets, fields, status_label = nil, {}, {}, {}, nil
end

function close()
  vlc.deactivate()
end

function input_changed()
  if not app_dir then init() end
  if w.sync then auto_sync = w.sync:get_checked() end
  if auto_sync and running() then EXPORT_PLAYLIST(true) end
end
