# VLC-DLNA: a DLNA/UPnP media server for VLC

VLC-DLNA shares folders and the VLC playlist with TVs, game consoles, phones and other DLNA devices. It converts
formats a device cannot play, keeps a media library with watched status, and can delete files, even while they are
streaming. Inside VLC you get a window with a file browser and all settings, plus an entry in the sidebar.

It is a single program with no runtime to install. ffmpeg is optional but recommended.

## Install

On a Mac with Homebrew:

```bash
brew install mrnedimboztepe/tap/vlc-dlna
vlc-dlna install
```

On Windows and Linux, download the archive for your system from the
[releases page](https://github.com/MrNedimBoztepe/vlc-dlna/releases), unpack it and run `vlc-dlna install` once in
that folder. Windows SmartScreen warns about the unsigned program; choose "More info" and "Run anyway". Without
Homebrew, macOS blocks the downloaded program until you run `xattr -d com.apple.quarantine vlc-dlna`.

Run `vlc-dlna install` again after every update. It copies the program to `~/.vlc-dlna`, puts three small Lua scripts into VLC's `lua` folder, enables the sidebar
watcher in VLC's `vlcrc`, starts the server at login and starts it right away. `vlc-dlna uninstall` reverses all of
that and keeps your settings.

Homebrew installs ffmpeg along with vlc-dlna. On Windows and Linux, install it yourself for converting, thumbnails
and metadata: `winget install ffmpeg` or `sudo apt install ffmpeg`. mediainfo is optional;
it only fills in metadata when ffprobe is missing.

Then restart VLC and open the extension:

- macOS: menu VLC > Extensions > DLNA media server
- Windows and Linux: menu View > DLNA media server

On macOS, media on an external drive may need Full Disk Access for the server. In System Settings > Privacy &
Security > Full Disk Access, click "+", press Cmd+Shift+G and add `~/.vlc-dlna/vlc-dlna`. Without it the library
stays empty after login.

The server also runs without VLC:

```bash
vlc-dlna -share ~/Movies -name "Living room"
```

The web interface is at `http://<computer-ip>:9050/web` and works on phones too.

### Build from source

Needs Go 1.22 or newer. The binary has no cgo, so it cross-compiles for every system:

```bash
go build -trimpath -ldflags="-s -w" -o vlc-dlna .
GOOS=windows GOARCH=amd64 go build -o vlc-dlna.exe .
```

## How it fits together

| Part | File | Job |
|---|---|---|
| Server | `*.go` | DLNA server. Converts and makes thumbnails with ffmpeg, otherwise with VLC |
| Web interface | `web.html` | Embedded into the program |
| Extension | `extension/vlc_dlna.lua` | Window in VLC: browser, start and stop, shares, settings, deleting |
| Sidebar | `extension/vlc_dlna_sd.lua` | "DLNA media server" entry in the VLC sidebar |
| Watcher | `extension/vlc_dlna_watch.lua` | Small Lua interface that lets the sidebar refresh live (see below) |

The Lua scripts are embedded too; `vlc-dlna install` writes them into VLC. VLC Lua cannot send UDP multicast, which
device discovery (SSDP) needs, so the server runs as its own process and keeps running when VLC closes.

## Features

- Discovery over SSDP as MediaServer:1 with ContentDirectory, ConnectionManager and X_MS_MediaReceiverRegistrar
  (for Xbox).
- Renderer profiles, detected automatically: Samsung, LG, Sony Bravia, Panasonic, Philips, PlayStation, Xbox,
  VLC/Kodi/BubbleUPnP and a generic profile. Your own profiles go under `renderers` in the configuration.
- Formats a device cannot play get converted: H.264 and AC-3 in MPEG-TS, audio as MP3. ffmpeg does this when
  installed, on a Mac with the graphics chip (VideoToolbox), otherwise VLC does. VLC burns in text subtitles because
  the Homebrew ffmpeg lacks libass.
- If the picture already suits the device (say H.264 in MKV with DTS audio), only the audio gets converted and the
  video passes through unchanged. That is faster and keeps the quality.
- Preferred audio and subtitle languages (e.g. `eng, deu`). TVs otherwise always play the first audio track; the
  server picks the right one and only copies the picture, which costs almost no CPU. Subtitle modes: `auto` shows
  subtitles only for a foreign audio language and otherwise forced ones only, plus `always`, `forced` and `off`.
  External subtitles with a language tag (`Movie.en.srt`) are recognised.
- Started videos get a "▶ Resume from 23:15" entry, and the TV starts there.
- A `#--TRANSCODE--#` folder with one entry per audio track and subtitle, e.g. "[Audio 2: German AC3 5.1]".
- Seeking in converted streams (DLNA TimeSeekRange), with the total duration sent to the device.
- External subtitles (srt, ass, ssa, sub, vtt, smi) for Samsung, LG and Philips (CaptionInfoEx).
- Thumbnails for videos and photos, covers (`cover.jpg`, `folder.jpg`) for music and folders.
- Recently added, M3U playlists as folders, web streams (internet radio) and the VLC playlist.
- Search (UPnP Search) by title and media type.
- Devices get change notifications (GENA events).
- Metadata such as duration, resolution, codecs, bitrate and tags come from ffprobe, mediainfo, Spotlight (Finder
  data) or the built-in MKV/MP4 reader, in that order. The server reads them in the background and keeps them in
  `cache/meta.json`.

### Media library

The "Media library" folder sits at the top of the share list:

| Section | Contents |
|---|---|
| Videos | All videos, movies, series (series, season, episode), recently added, not watched, in progress, watched |
| Music | Artists, albums, genres, all tracks (from the tags) |
| Photos | All photos, by year and month (EXIF date, otherwise file date) |

- Series are detected from the file name: `Show.S01E02.Title.mkv`, `Show 1x02.mkv` or `Show/Season 1/S01E02.mkv`.
- Movie titles get cleaned up: `The.Godfather.1972.German.1080p.BluRay.x264.mkv` becomes "The Godfather (1972)".
- A video counts as watched once 85 % of it has streamed (adjustable). Watched titles get a ✓. The web interface
  has a button to change the status.

### Deleting

| From | How |
|---|---|
| A device | UPnP `DestroyObject`, e.g. in BubbleUPnP, Kodi or other control points. Off by default because any device on the network could use it; turn on "Allow deleting from DLNA devices and apps" in the settings. Files are then marked deletable (`restricted="0"`) |
| Web interface | Tap "Delete" under "Playing now" or in the library, also while streaming |
| VLC | "Delete current file from the server" or in the browser. On success VLC stops the file and moves to the next one |

The server ends running streams of a file before deleting it. By default the file goes to the trash (on macOS
through Finder, so "Put Back" works; the Windows recycle bin; the freedesktop trash on Linux). Matching subtitle
files go with it. Only files inside shared folders can be deleted.

Most TVs have no delete button. The web interface on a phone and apps like BubbleUPnP fill that gap.

### One share per device

Turn on "One share per device" in the settings, and each device on the network sees a single share. Under
"Devices on the network" you pick the share for each device and a default for devices without one ("Nothing" is
allowed). A device that is limited this way finds nothing from other shares, not in the folders, the media library,
"Recently added" or the search, and not by a direct link. This computer always sees everything.

The server tells devices apart by their MAC address, so a new IP from the router changes nothing. It reads the
address from the system's ARP table, which only works for devices in the same network without a router in between.
On macOS the server needs the Local Network permission for that (System Settings, Privacy & Security, Local
Network). Without it every device gets the default share. Phones with a rotating private Wi-Fi address also fall
back to the default when their address changes.

This keeps content apart in a household. It is not access control: DLNA has no login, and anyone who sets their
device to someone else's MAC address sees that share.

## Browser in the VLC window

VLC > Extensions > DLNA media server opens on the "Browse" page, a folder browser where nothing starts on its own.
Select an entry and press "Open / Play": folders open, VLC plays files locally from disk, and "Resume from …" jumps
to the saved position. The top row shows the path, and "Back" goes up one level. There are also buttons for adding
to the playlist, playing a folder, marking watched or unwatched and, with "Confirm delete" ticked, deleting from disk.

## Sidebar in VLC

Under INTERNET > DLNA media server (`lua/sd/vlc_dlna_sd.lua`):

- When VLC starts, the server starts too if it is not running yet. Switch this off with "Start the server when VLC
  starts".
- Double-clicking Settings, Active streams and devices, Media library or Manage shares opens that page in the browser.
- Videos, music and photos show the media library as folders. Expand them with the triangle or the right arrow key,
  which plays nothing. Double-clicking a file plays it straight from disk.
- New, deleted and renamed files show up without restarting VLC. The server checks the folders every 5 seconds. On
  an external drive macOS sometimes needs up to 40 seconds after a change before the server sees it. A rebuild
  collapses open folders. Changing the watched status does not trigger a rebuild.
- Shared folders open directly in VLC.
- Restart server.

In VLC, double-clicking a folder always starts playback. That is built into VLC and an extension cannot change it.
Custom sidebar entries always appear under INTERNET.

About live refresh: on quit VLC waits until the sidebar script returns and cannot cancel it, so a loop in there would
keep VLC from closing. The watcher (`vlc_dlna_watch.lua`, a Lua interface) therefore writes a heartbeat to
`~/.vlc-dlna/vlc-alive` every 0.3 seconds. VLC stops interfaces before the sidebar; once the heartbeat stops, the
sidebar ends and VLC closes within about a second. `vlc-dlna install` adds `extraintf=…:luaintf` and
`lua-intf=vlc_dlna_watch` to VLC's `vlcrc` and leaves other entries alone. If `lua-intf` already holds something
else, it changes nothing and the sidebar only refreshes after restarting VLC. Without the watcher no loop runs.

The server also appears under Local Network > Universal Plug'n'Play. VLC only loads a server's contents there after
you "play" it with a double-click, and then starts the first movie. That is true for any DLNA server, so on the Mac
use the DLNA media server entry instead. TVs and apps keep using DLNA.

## Settings in the browser

`http://127.0.0.1:9050/web` has an overview (streams, devices with profile choice, restart), the library with
deleting, all settings, and shares and streams. Settings and shares can only be changed on the computer itself, not
from other devices on the home network.

## Settings in VLC

| Page | Contents |
|---|---|
| Browse | Folder browser for playing, marking and deleting |
| Status | Start, stop and restart the server, stop streams, share the playlist, delete the current file |
| Shares | Add and remove folders |
| General | Name, port, network IP, VLC path, display options, thumbnails, autostart at login |
| Transcoding | Resolution, bitrate, encoder speed, audio codec, ffmpeg or VLC, graphics chip, languages and subtitles |
| Library | Media library, watched threshold, music options, metadata source, ffprobe and mediainfo paths, rescan |
| Deleting & security | Allow deleting, trash or permanent, web access on the home network |
| Devices | Detected devices, assign a fixed profile |
| Web streams | Manage internet radio and IPTV addresses |

The server checks every value. If a change needs a restart (port, IP), it restarts on its own. Requests from the
computer itself get the VLC profile automatically, so nothing gets converted without need.

## Configuration file (`~/.vlc-dlna/config.json`)

| Key | Default | Meaning |
|---|---|---|
| `name` | `VLC media server` | Name on the network |
| `port` | `9050` | HTTP port |
| `bind_ip` | automatic | Network IP, if the computer has several |
| `shares` | `[]` | Folders (path or `{"path":…, "name":…}`) |
| `web_streams` | `[]` | `[{"title":"Radio", "url":"http://…/stream.mp3"}]` |
| `allow_delete` | `true` | Allow deleting at all |
| `delete_via_upnp` | `true` | Allow deleting from DLNA devices |
| `delete_mode` | `trash` | `trash` or `permanent` |
| `delete_sidecars` | `true` | Delete subtitles too |
| `web_lan_access` | `true` | Web interface (browse and delete) on the LAN. Managing folders stays local only |
| `transcode` | H.264 8 Mbit/s, 1080p, AC-3 448k | Converting settings |
| `show_transcode_folder`, `show_recent`, `thumbnails`, `hide_extensions` | `true` | Display options |
| `recent_count` | `50` | Entries in "Recently added" |
| `thumbnail_seek`, `thumbnail_workers` | `30`, `2` | Second for the thumbnail, parallel thumbnail jobs |
| `start_with_vlc` | `true` | The sidebar starts the server when VLC starts |
| `share_per_device` | `false` | Each device sees only one share |
| `device_shares` | empty | Share per MAC address, `default` for all others (`{"default": "/Media/Kids"}`) |
| `renderers`, `renderer_overrides` | empty | Own device profiles, fixed profile per IP (`{"192.168.1.20": "Samsung TV"}`) |
| `vlc_path` | automatic | Path to VLC, if it is not found |
| `metadata_source` | `auto` | `auto`, `ffprobe`, `mediainfo`, `spotlight`, `builtin` or `off` |
| `ffprobe_path`, `mediainfo_path` | automatic | Paths, if not in PATH |
| `smart_transcode` | `true` | Convert only the audio when the picture fits |
| `transcode_engine` | `auto` | `auto` (ffmpeg, otherwise VLC), `ffmpeg` or `vlc` |
| `hw_accel` | `true` | Graphics chip for converting (macOS, ffmpeg) |
| `audio_languages` | `eng` | Preferred audio languages, order matters |
| `subtitle_languages` | `eng` | Preferred subtitle languages |
| `subtitle_mode` | `auto` | `auto`, `always`, `forced` or `off` |
| `language_transcode` | `true` | Convert if needed to get the preferred audio track |
| `show_resume` | `true` | "Resume from …" entries |
| `show_media_library` | `true` | "Media library" folder |
| `watched_threshold` | `85` | Percentage from which a video counts as watched |
| `mark_watched` | `true` | Check mark before watched titles |
| `show_music_library`, `music_tag_titles` | `true` | Music by tags |

## Security

- Write API calls need the token from `~/.vlc-dlna/token`, so other websites cannot delete anything (CSRF
  protection).
- The server rejects paths outside the shares.
- The lists with local file paths (`/api/browse.txt`, `/api/tree.txt`) are only served to the computer itself.
- With `web_lan_access` and `delete_via_upnp` any device on the home network can delete files. On other or public
  networks set both to `false`.

## Speed

Measured on a Mac with about 1,400 files on an external drive, fetched from the same computer:

- Direct streaming with `sendfile`, no copying: about 540 MB/s for one stream. The drive was the limit; any home
  network is slower.
- Browsing the library: about 8,000 requests per second with 8 parallel clients (directory cache with mtime
  checks).
- About 15 MB of memory.
- Each device gets at most one conversion process. Thumbnails are made once and then come from the cache.

## Known limits

- Without ffprobe or mediainfo, TS, AVI and WMV files have no metadata. Spotlight and the built-in reader only know
  MP4, MOV, MKV and music. Fix: `brew install ffmpeg mediainfo`.
- No online data such as covers or descriptions from TMDb or IMDb.
- Watched status is per file, not per device.
- Language choice and resume apply to TVs and apps with a fixed profile. VLC, Kodi and BubbleUPnP pick tracks
  themselves.

## Tests

```bash
go test ./...
```

The format test starts a test server with its own share and checks the line format of `/api/browse.txt`, which the
VLC browser reads by column: column count, local path, the start second of "Resume" and file names with a tab. It
needs ffmpeg and ffprobe and is skipped without them. Further tests cover the `vlcrc` merge done by `install` and
the episode and movie title parsing.

## License

GPL-3.0, see [LICENSE](LICENSE). VLC itself is GPL licensed as well.
