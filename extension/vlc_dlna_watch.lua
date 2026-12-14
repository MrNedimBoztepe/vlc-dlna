--[[
  VLC-DLNA: watcher interface for the sidebar.

  Writes a heartbeat to ~/.vlc-dlna/vlc-alive every 0.3 s. The sidebar (vlc_dlna_sd.lua)
  only refreshes while this heartbeat keeps changing. On quit VLC stops the interfaces
  first; the sidebar notices and ends instead of keeping VLC from closing.

  Enabled in vlcrc with:  extraintf=luaintf   lua-intf=vlc_dlna_watch
]]
local is_win = (os.getenv("OS") or ""):match("Windows") ~= nil
local sep = is_win and "\\" or "/"
local home = os.getenv("HOME") or os.getenv("USERPROFILE") or "."
local file = home .. sep .. ".vlc-dlna" .. sep .. "vlc-alive"
local n = 0
while true do
  n = n + 1
  local f = io.open(file, "w")
  if f then f:write(tostring(n)); f:close() end
  vlc.misc.mwait(vlc.misc.mdate() + 300000)
end
