package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

var VERSION = "dev" // set at release time via -ldflags "-X main.VERSION=…"

var (
	APP_DIR       = appDir()
	CONFIG_FILE   = filepath.Join(APP_DIR, "config.json")
	TOKEN_FILE    = filepath.Join(APP_DIR, "token")
	PLAYLIST_FILE = filepath.Join(APP_DIR, "vlc_playlist.m3u")
	CACHE_DIR     = filepath.Join(APP_DIR, "cache")
	LOG_FILE      = filepath.Join(APP_DIR, "server.log")
)

func appDir() string {
	if d := os.Getenv("VLC_DLNA_HOME"); d != "" {
		return d
	}
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".vlc-dlna")
}

func defaultConfig() map[string]any {
	return map[string]any{
		"name": "VLC media server", "port": 9050.0, "uuid": "", "bind_ip": "",
		"shares": []any{}, "web_streams": []any{},
		"hide_extensions": true, "show_transcode_folder": true, "show_recent": true, "recent_count": 50.0,
		"thumbnails": true, "thumbnail_seek": 30.0, "thumbnail_workers": 2.0,
		"allow_delete": true, "delete_via_upnp": false, "delete_mode": "trash", "delete_sidecars": true,
		"web_lan_access": true, "vlc_path": "", "share_per_device": false, "device_shares": map[string]any{},
		"transcode": map[string]any{
			"video_bitrate": 8000.0, "max_width": 1920.0, "max_height": 1080.0, "x264_preset": "veryfast",
			"audio_codec": "a52", "audio_bitrate": 448.0, "audio_only_codec": "mp3", "audio_only_bitrate": 320.0,
		},
		"renderers": []any{}, "renderer_overrides": map[string]any{},
		"start_with_vlc": true, "metadata_source": "auto", "ffprobe_path": "", "mediainfo_path": "",
		"smart_transcode": true, "show_music_library": true, "music_tag_titles": true,
		"transcode_engine": "auto", "ffmpeg_path": "", "hw_accel": true,
		"audio_languages": "eng", "subtitle_languages": "eng", "subtitle_mode": "auto",
		"language_transcode": true, "show_resume": true, "show_media_library": true,
		"watched_threshold": 85.0, "mark_watched": true,
	}
}

type setting struct {
	typ     string
	lim     []string // choice: allowed values; int: [min, max]
	restart bool
}

var SETTINGS = map[string]setting{
	"name": {"str", nil, false}, "port": {"int", []string{"1024", "65535"}, true},
	"bind_ip": {"ip", nil, true}, "vlc_path": {"str", nil, false},
	"hide_extensions": {"bool", nil, false}, "show_transcode_folder": {"bool", nil, false},
	"show_recent": {"bool", nil, false}, "recent_count": {"int", []string{"5", "1000"}, false},
	"thumbnails": {"bool", nil, false}, "thumbnail_seek": {"int", []string{"0", "3600"}, false},
	"thumbnail_workers": {"int", []string{"1", "8"}, true},
	"allow_delete":      {"bool", nil, false}, "delete_via_upnp": {"bool", nil, false},
	"delete_mode":     {"choice", []string{"trash", "permanent"}, false},
	"delete_sidecars": {"bool", nil, false}, "web_lan_access": {"bool", nil, false}, "share_per_device": {"bool", nil, false},
	"transcode.video_bitrate":      {"int", []string{"500", "100000"}, false},
	"transcode.max_width":          {"int", []string{"320", "7680"}, false},
	"transcode.max_height":         {"int", []string{"240", "4320"}, false},
	"transcode.x264_preset":        {"choice", []string{"ultrafast", "superfast", "veryfast", "faster", "fast", "medium"}, false},
	"transcode.audio_codec":        {"choice", []string{"a52", "mp4a", "mpga"}, false},
	"transcode.audio_bitrate":      {"int", []string{"64", "640"}, false},
	"transcode.audio_only_bitrate": {"int", []string{"64", "320"}, false},
	"start_with_vlc":               {"bool", nil, false},
	"metadata_source":              {"choice", []string{"auto", "ffprobe", "mediainfo", "spotlight", "builtin", "off"}, false},
	"ffprobe_path":                 {"str", nil, false}, "mediainfo_path": {"str", nil, false},
	"smart_transcode":  {"bool", nil, false},
	"transcode_engine": {"choice", []string{"auto", "ffmpeg", "vlc"}, false},
	"ffmpeg_path":      {"str", nil, false}, "hw_accel": {"bool", nil, false},
	"audio_languages": {"str", nil, false}, "subtitle_languages": {"str", nil, false},
	"subtitle_mode":      {"choice", []string{"auto", "always", "forced", "off"}, false},
	"language_transcode": {"bool", nil, false}, "show_resume": {"bool", nil, false},
	"show_media_library": {"bool", nil, false}, "watched_threshold": {"int", []string{"50", "100"}, false},
	"mark_watched": {"bool", nil, false}, "show_music_library": {"bool", nil, false},
	"music_tag_titles": {"bool", nil, false},
}

// Order in which the web interface and the VLC extension show the settings
var SETTING_ORDER = []string{"name", "port", "bind_ip", "vlc_path", "start_with_vlc", "hide_extensions",
	"show_transcode_folder", "show_recent", "recent_count", "thumbnails", "thumbnail_seek", "thumbnail_workers",
	"transcode.max_width", "transcode.max_height", "transcode.video_bitrate", "transcode.x264_preset",
	"transcode.audio_codec", "transcode.audio_bitrate", "transcode.audio_only_bitrate", "transcode_engine",
	"ffmpeg_path", "hw_accel", "audio_languages", "subtitle_languages", "subtitle_mode", "language_transcode",
	"show_resume", "metadata_source", "ffprobe_path", "mediainfo_path", "smart_transcode", "show_media_library",
	"watched_threshold", "mark_watched", "show_music_library", "music_tag_titles", "allow_delete",
	"delete_via_upnp", "delete_mode", "delete_sidecars", "web_lan_access", "share_per_device"}

var SETTING_LABELS = map[string][3]string{
	"name":                         {"General", "Server name", "How the server shows up on TVs and other devices"},
	"port":                         {"General", "HTTP port", "Changing it restarts the server"},
	"bind_ip":                      {"General", "Network IP", "Empty = automatic. Changing it restarts the server"},
	"vlc_path":                     {"General", "Path to VLC", "Empty = search automatically"},
	"start_with_vlc":               {"General", "Start the server when VLC starts", ""},
	"hide_extensions":              {"Display", "Hide file extensions", ""},
	"show_transcode_folder":        {"Display", "Show the #--TRANSCODE--# folder", ""},
	"show_recent":                  {"Display", "Show \"Recently added\"", ""},
	"recent_count":                 {"Display", "Number of \"Recently added\" items", ""},
	"thumbnails":                   {"Thumbnails", "Create thumbnails", ""},
	"thumbnail_seek":               {"Thumbnails", "Take the picture at second", ""},
	"thumbnail_workers":            {"Thumbnails", "Parallel thumbnail jobs", "Changing it restarts the server"},
	"transcode.max_width":          {"Transcoding", "Max. width", ""},
	"transcode.max_height":         {"Transcoding", "Max. height", ""},
	"transcode.video_bitrate":      {"Transcoding", "Video bitrate (kbit/s)", "Rough values: 4K 25000 · 1080p 8000 · 720p 4000 · 480p 1500"},
	"transcode.x264_preset":        {"Transcoding", "Encoder speed", "veryfast is a good compromise"},
	"transcode.audio_codec":        {"Transcoding", "Audio codec in videos", "a52 = AC-3/Dolby Digital, mp4a = AAC"},
	"transcode.audio_bitrate":      {"Transcoding", "Audio bitrate (kbit/s)", ""},
	"transcode.audio_only_bitrate": {"Transcoding", "Music to MP3 bitrate (kbit/s)", ""},
	"transcode_engine":             {"Transcoding", "Convert with", "auto = ffmpeg (faster, more exact seeking), otherwise VLC"},
	"ffmpeg_path":                  {"Transcoding", "Path to ffmpeg", "Empty = search automatically"},
	"hw_accel":                     {"Transcoding", "Use the graphics chip for converting (VideoToolbox)", "Much less CPU load; Mac with ffmpeg only"},
	"audio_languages":              {"Languages", "Preferred audio languages", "Order matters, e.g. \"eng, deu\" (en, ger, de work too)"},
	"subtitle_languages":           {"Languages", "Preferred subtitle languages", "e.g. \"eng, deu\""},
	"subtitle_mode":                {"Languages", "Subtitles", "auto = only for a foreign audio language (otherwise forced only) · always · forced = forced only · off"},
	"language_transcode":           {"Languages", "Convert if needed to get the preferred audio track", "TVs otherwise always play the first track. The picture is only copied"},
	"show_resume":                  {"Media library", "Show \"Resume from …\" before started videos", ""},
	"metadata_source":              {"Metadata", "Metadata source", "auto = ffprobe, then mediainfo, then Spotlight (Finder), then the built-in MKV/MP4 reader"},
	"ffprobe_path":                 {"Metadata", "Path to ffprobe", "Empty = search automatically"},
	"mediainfo_path":               {"Metadata", "Path to mediainfo", "Empty = search automatically"},
	"smart_transcode":              {"Metadata", "Decide by codec (convert only the audio when the picture fits)", "Faster, and the picture keeps its quality"},
	"show_media_library":           {"Media library", "Show the \"Media library\" folder", "Movies, series by season, watched or not, music, photos by date"},
	"watched_threshold":            {"Media library", "Mark as watched from (%)", "How far a video has to play"},
	"mark_watched":                 {"Media library", "Mark watched titles with ✓", "Check mark before the title on the TV"},
	"show_music_library":           {"Media library", "Show music by artist, album and genre", ""},
	"music_tag_titles":             {"Media library", "Take music titles from the tags instead of the file name", ""},
	"allow_delete":                 {"Deleting & security", "Allow deleting files", ""},
	"delete_via_upnp":              {"Deleting & security", "Allow deleting from DLNA devices and apps", "e.g. BubbleUPnP, Kodi"},
	"delete_mode":                  {"Deleting & security", "Deleted files", "trash = move to trash, permanent = delete for good"},
	"delete_sidecars":              {"Deleting & security", "Also delete matching subtitles", ""},
	"web_lan_access":               {"Deleting & security", "Web interface reachable on the home network", "Then every device on the home network can browse and delete"},
	"share_per_device":             {"Deleting & security", "One share per device", "Each device sees only the share you pick for it under Devices, recognized by its MAC address. Devices without one see nothing. This computer sees everything"},
}

// Config keeps the JSON configuration as a free-form map.
type Config struct {
	parent *Config // set on a view made by WithShares
	shares []any
	path   string
	mu     sync.RWMutex
	saveMu sync.Mutex
	data   map[string]any
}

func NewConfig(path string) *Config {
	c := &Config{path: path, data: defaultConfig()}
	c.load()
	return c
}

func (c *Config) load() {
	c.mu.Lock()
	if b, err := os.ReadFile(c.path); err == nil {
		var user map[string]any
		if err := json.Unmarshal(b, &user); err != nil {
			// keep the user's file: the defaults saved below would overwrite it
			os.Rename(c.path, c.path+".broken")
			logf("ERROR", "Config is not valid JSON (%v), kept it as %s.broken", err, c.path)
		}
		for k, v := range user {
			if vm, ok := v.(map[string]any); ok {
				if dm, ok := c.data[k].(map[string]any); ok && k != "renderer_overrides" {
					for kk, vv := range vm {
						dm[kk] = vv
					}
					continue
				}
			}
			c.data[k] = v
		}
	}
	needSave := c.data["uuid"] == "" || c.data["uuid"] == nil
	if needSave {
		c.data["uuid"] = newUUID()
	}
	c.mu.Unlock()
	if needSave {
		c.Save()
	}
}

func (c *Config) Save() {
	c.saveMu.Lock() // two writers on the same .tmp file can leave broken JSON
	defer c.saveMu.Unlock()
	c.mu.RLock()
	b, _ := json.MarshalIndent(c.data, "", "  ")
	c.mu.RUnlock()
	os.MkdirAll(filepath.Dir(c.path), 0o755)
	tmp := c.path + ".tmp"
	if os.WriteFile(tmp, b, 0o644) == nil {
		os.Rename(tmp, c.path)
	}
}

// WithShares returns a view of c that reads every setting from c but sees only the given shares.
func (c *Config) WithShares(shares []any) *Config { return &Config{parent: c, shares: shares} }

func (c *Config) Get(k string) any {
	if c.parent != nil {
		if k == "shares" {
			return c.shares
		}
		return c.parent.Get(k)
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if v, ok := c.data[k]; ok {
		return v
	}
	return defaultConfig()[k]
}

func (c *Config) Set(k string, v any) {
	if c.parent != nil {
		c.parent.Set(k, v)
		return
	}
	c.mu.Lock()
	c.data[k] = v
	c.mu.Unlock()
	c.Save()
}

func (c *Config) Str(k string) string { return asStr(c.Get(k)) }
func (c *Config) Bool(k string) bool  { return asBool(c.Get(k)) }
func (c *Config) Int(k string) int    { return asInt(c.Get(k)) }
func (c *Config) Map(k string) map[string]any {
	m, _ := c.Get(k).(map[string]any)
	if m == nil {
		m = map[string]any{}
	}
	return m
}
func (c *Config) List(k string) []any { l, _ := c.Get(k).([]any); return l }

// Snapshot returns a deep copy (for JSON output).
func (c *Config) Snapshot() map[string]any {
	c.mu.RLock()
	b, _ := json.Marshal(c.data)
	c.mu.RUnlock()
	var m map[string]any
	json.Unmarshal(b, &m)
	return m
}

func asStr(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case nil:
		return ""
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		if x {
			return "true"
		}
		return "false"
	}
	return fmt.Sprint(v)
}

func asBool(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case float64:
		return x != 0
	case string:
		return x != ""
	}
	return false
}

func asInt(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case string:
		n, _ := strconv.Atoi(x)
		return n
	}
	return 0
}

func SettingGet(c *Config, key string) any {
	if a, b, ok := strings.Cut(key, "."); ok {
		if v, ok := c.Map(a)[b]; ok {
			return v
		}
		return defaultConfig()[a].(map[string]any)[b]
	}
	return c.Get(key)
}

// SettingSet validates and saves. Returns ok, message, restart needed.
func SettingSet(c *Config, key, raw string) (bool, string, bool) {
	s, ok := SETTINGS[key]
	if !ok {
		return false, "Unknown setting: " + key, false
	}
	raw = strings.TrimSpace(raw)
	var val any
	switch s.typ {
	case "bool":
		switch strings.ToLower(raw) {
		case "1", "true", "yes", "on":
			val = true
		default:
			val = false
		}
	case "int":
		n, err := strconv.Atoi(raw)
		if err != nil {
			return false, fmt.Sprintf("Invalid value for %s: %s", key, raw), false
		}
		lo, _ := strconv.Atoi(s.lim[0])
		hi, _ := strconv.Atoi(s.lim[1])
		if n < lo || n > hi {
			return false, fmt.Sprintf("%s must be between %d and %d", key, lo, hi), false
		}
		val = float64(n)
	case "choice":
		found := false
		for _, x := range s.lim {
			found = found || x == raw
		}
		if !found {
			return false, fmt.Sprintf("%s: allowed values are %s", key, strings.Join(s.lim, ", ")), false
		}
		val = raw
	case "ip":
		if raw != "" && net.ParseIP(raw).To4() == nil {
			return false, fmt.Sprintf("Invalid value for %s: %s", key, raw), false
		}
		val = raw
	default:
		if key == "name" && raw == "" {
			return false, "Name must not be empty", false
		}
		if key == "vlc_path" && raw != "" {
			if _, err := os.Stat(raw); err != nil {
				return false, "VLC not found: " + raw, false
			}
		}
		val = raw
	}
	if fmt.Sprint(SettingGet(c, key)) == fmt.Sprint(val) {
		return true, "unchanged", false
	}
	c.mu.Lock()
	if a, b, ok := strings.Cut(key, "."); ok {
		m, _ := c.data[a].(map[string]any)
		if m == nil {
			m = map[string]any{}
			c.data[a] = m
		}
		m[b] = val
	} else {
		c.data[key] = val
	}
	c.mu.Unlock()
	c.Save()
	return true, "saved", s.restart
}

func newUUID() string {
	b := make([]byte, 16)
	rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

func LoadToken() string {
	os.MkdirAll(APP_DIR, 0o755)
	if b, err := os.ReadFile(TOKEN_FILE); err == nil {
		if t := strings.TrimSpace(string(b)); t != "" {
			return t
		}
	}
	b := make([]byte, 16)
	rand.Read(b)
	t := hex.EncodeToString(b)
	os.WriteFile(TOKEN_FILE, []byte(t), 0o600)
	return t
}
