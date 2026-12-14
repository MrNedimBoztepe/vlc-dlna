package main

import (
	"encoding/base64"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// --------------------------------------------------------------------------- //
// Medientypen
// --------------------------------------------------------------------------- //

var VIDEO = map[string]string{
	"mp4": "video/mp4", "m4v": "video/mp4", "mkv": "video/x-matroska", "avi": "video/x-msvideo",
	"divx": "video/x-msvideo", "mov": "video/quicktime", "wmv": "video/x-ms-wmv", "asf": "video/x-ms-asf",
	"mpg": "video/mpeg", "mpeg": "video/mpeg", "vob": "video/mpeg", "ts": "video/mpeg", "m2ts": "video/mpeg",
	"mts": "video/mpeg", "webm": "video/webm", "flv": "video/x-flv", "3gp": "video/3gpp", "ogv": "video/ogg",
	"rmvb": "application/vnd.rn-realmedia-vbr", "rm": "application/vnd.rn-realmedia",
}
var AUDIO = map[string]string{
	"mp3": "audio/mpeg", "flac": "audio/flac", "m4a": "audio/mp4", "aac": "audio/aac", "wav": "audio/wav",
	"ogg": "audio/ogg", "oga": "audio/ogg", "opus": "audio/ogg", "wma": "audio/x-ms-wma", "aiff": "audio/aiff",
	"aif": "audio/aiff", "ape": "audio/x-ape", "mka": "audio/x-matroska", "dsf": "audio/x-dsf", "ac3": "audio/ac3",
}
var IMAGE = map[string]string{
	"jpg": "image/jpeg", "jpeg": "image/jpeg", "png": "image/png", "gif": "image/gif", "bmp": "image/bmp",
	"webp": "image/webp", "tif": "image/tiff", "tiff": "image/tiff", "heic": "image/heic",
}
var SUBS = map[string]string{"srt": "text/srt", "ass": "text/x-ass", "ssa": "text/x-ssa", "sub": "text/x-sub",
	"vtt": "text/vtt", "smi": "smi/caption"}
var PLAYLIST_EXT = []string{"m3u", "m3u8"}
var COVER_NAMES = []string{"cover.jpg", "folder.jpg", "front.jpg", "albumart.jpg", "cover.png", "folder.png"}
var DLNA_PN = map[string]string{"jpg": "JPEG_LRG", "jpeg": "JPEG_LRG", "png": "PNG_LRG", "mp3": "MP3",
	"wma": "WMABASE", "m4a": "AAC_ISO_320", "aac": "AAC_ADTS_320"}
var UPNP_CLASS = map[string]string{"video": "object.item.videoItem", "audio": "object.item.audioItem.musicTrack",
	"image": "object.item.imageItem.photo"}

func extOf(p string) string { return strings.TrimPrefix(strings.ToLower(filepath.Ext(p)), ".") }

func mediaKind(p string) string {
	if strings.HasPrefix(filepath.Base(p), ".") { // u. a. macOS-Hilfsdateien "._Film.mp4"
		return ""
	}
	e := extOf(p)
	switch {
	case VIDEO[e] != "":
		return "video"
	case AUDIO[e] != "":
		return "audio"
	case IMAGE[e] != "":
		return "image"
	}
	return ""
}

func mimeOf(p string) string {
	e := extOf(p)
	for _, m := range []map[string]string{VIDEO, AUDIO, IMAGE, SUBS} {
		if v := m[e]; v != "" {
			return v
		}
	}
	return "application/octet-stream"
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

var natRe = regexp.MustCompile(`\d+`)

// naturalLess compares numbers as numbers and the rest case-insensitively.
func naturalLess(a, b string) bool {
	ka, kb := natKey(strings.ToLower(a)), natKey(strings.ToLower(b))
	for i := 0; i < len(ka) && i < len(kb); i++ {
		x, y := ka[i], kb[i]
		if x.isNum && y.isNum {
			if x.n != y.n {
				return x.n < y.n
			}
			continue
		}
		if x.isNum != y.isNum { // numbers sort before text
			return x.isNum
		}
		if x.s != y.s {
			return x.s < y.s
		}
	}
	return len(ka) < len(kb)
}

type natPart struct {
	isNum bool
	n     float64
	s     string
}

func natKey(s string) []natPart {
	var out []natPart
	last := 0
	for _, m := range natRe.FindAllStringIndex(s, -1) {
		out = append(out, natPart{s: s[last:m[0]]})
		n, _ := strconv.ParseFloat(s[m[0]:m[1]], 64)
		out = append(out, natPart{isNum: true, n: n})
		last = m[1]
	}
	return append(out, natPart{s: s[last:]})
}

func dlnaFeatures(kind, pn string, transcoded bool) string {
	var parts []string
	if pn != "" {
		parts = append(parts, "DLNA.ORG_PN="+pn)
	}
	if transcoded {
		parts = append(parts, "DLNA.ORG_OP=10;DLNA.ORG_CI=1")
	} else {
		parts = append(parts, "DLNA.ORG_OP=01;DLNA.ORG_CI=0")
	}
	flags := "01700000000000000000000000000000"
	if kind == "image" {
		flags = "00900000000000000000000000000000"
	}
	return strings.Join(append(parts, "DLNA.ORG_FLAGS="+flags), ";")
}

var xmlRepl = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
var xmlAttrRepl = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")

func xesc(s string) string  { return xmlRepl.Replace(s) }
func xattr(s string) string { return xmlAttrRepl.Replace(s) }

// --------------------------------------------------------------------------- //
// Objekt-IDs (zustandslos, umkehrbar)
// --------------------------------------------------------------------------- //

func b64e(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }

func b64d(s string) (string, error) {
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
	return string(b), err
}

func makeID(prefix string, parts ...string) string {
	return prefix + ":" + b64e(strings.Join(parts, "\x1f"))
}

// splitID: ok=false for a broken ID
func splitID(oid string) (string, []string, bool) {
	p, rest, found := strings.Cut(oid, ":")
	if !found {
		return oid, nil, true
	}
	s, err := b64d(rest)
	if err != nil {
		return p, nil, false
	}
	return p, strings.Split(s, "\x1f"), true
}

// --------------------------------------------------------------------------- //
// Renderer-Profile
// --------------------------------------------------------------------------- //

var BUILTIN_RENDERERS = []map[string]any{
	{"name": "VLC / Kodi / BubbleUPnP", "match": "VLC|Kodi|XBMC|BubbleUPnP|Lavf|foobar|mpv|Infuse",
		"video": "*", "audio": "*", "image": "*", "external_subs": true},
	{"name": "Samsung TV", "vcodecs": "h264 hevc mpeg4 mpeg2video vc1 vp9 av1 msmpeg4v3", "acodecs": "aac ac3 eac3 mp3 mp2 pcm flac opus vorbis wmav2", "match": "SEC_HHP|Samsung|WiseLink|Tizen",
		"video": "mp4 m4v mkv avi divx ts m2ts mts mov wmv asf mpg mpeg vob flv 3gp webm",
		"audio": "mp3 m4a aac flac wav wma ogg", "image": "jpg jpeg png gif bmp",
		"external_subs": true, "mime": map[string]any{"mkv": "video/x-mkv", "avi": "video/x-msvideo"}},
	{"name": "LG TV", "vcodecs": "h264 hevc mpeg4 mpeg2video vc1 vp9 av1", "acodecs": "aac ac3 eac3 mp3 mp2 pcm flac opus vorbis", "match": "LGE|webOS|LG-|LG TV|LG_DLNA",
		"video": "mp4 m4v mkv avi divx ts m2ts mts mov wmv asf mpg mpeg vob flv 3gp webm",
		"audio": "mp3 m4a aac flac wav wma ogg", "image": "jpg jpeg png gif bmp", "external_subs": true},
	{"name": "Sony Bravia", "vcodecs": "h264 hevc mpeg4 mpeg2video vp9", "acodecs": "aac ac3 eac3 mp3 mp2 pcm dts flac", "match": "BRAVIA|SonyDTV|Sony TV",
		"video": "mp4 m4v mkv ts m2ts mts avi wmv mpg mpeg 3gp", "audio": "mp3 m4a aac wav flac wma",
		"image": "jpg jpeg png", "external_subs": false},
	{"name": "Panasonic Viera", "vcodecs": "h264 hevc mpeg4 mpeg2video", "acodecs": "aac ac3 eac3 mp3 mp2 pcm dts flac", "match": "Panasonic|VIERA",
		"video": "mp4 m4v mkv ts m2ts mts avi mpg mpeg mov", "audio": "mp3 m4a aac wav flac",
		"image": "jpg jpeg png", "external_subs": false},
	{"name": "Philips TV", "vcodecs": "h264 hevc mpeg4 mpeg2video", "acodecs": "aac ac3 eac3 mp3 mp2 pcm dts flac", "match": "Philips",
		"video": "mp4 m4v mkv ts m2ts avi mpg mpeg wmv mov", "audio": "mp3 m4a aac wav flac wma",
		"image": "jpg jpeg png", "external_subs": true},
	{"name": "PlayStation", "vcodecs": "h264 mpeg4 mpeg2video", "acodecs": "aac ac3 mp3 mp2 pcm flac", "match": "PLAYSTATION|PS3|PS4|PS5",
		"video": "mp4 m4v mkv avi divx ts m2ts mts mpg mpeg", "audio": "mp3 m4a aac flac wav",
		"image": "jpg jpeg png bmp gif", "external_subs": false},
	{"name": "Xbox", "vcodecs": "h264 hevc mpeg4 vc1 mpeg2video", "acodecs": "aac ac3 eac3 mp3 wmav2 pcm dts flac", "match": "Xbox|Windows-Media-Player|NSPlayer",
		"video": "mp4 m4v mkv avi divx wmv asf mov ts m2ts", "audio": "mp3 wma m4a aac flac wav",
		"image": "jpg jpeg png gif bmp", "external_subs": false},
	{"name": "Generisch", "vcodecs": "h264 mpeg2video", "acodecs": "aac ac3 mp3 mp2 pcm", "match": "",
		"video": "mp4 m4v mpg mpeg ts", "audio": "mp3 m4a wav flac", "image": "jpg jpeg png gif",
		"external_subs": false},
}

type Renderer struct {
	Name         string
	patterns     []string                   // klein geschrieben, Teilstring-Suche
	formats      map[string]map[string]bool // nil = alles
	ExternalSubs bool
	mimeOver     map[string]string
	vcodecs      map[string]bool // nil = alles
	acodecs      map[string]bool
}

func set(s string) map[string]bool {
	m := map[string]bool{}
	for _, f := range strings.Fields(s) {
		m[f] = true
	}
	return m
}

func NewRenderer(d map[string]any) *Renderer {
	r := &Renderer{Name: asStr(d["name"]), formats: map[string]map[string]bool{}, mimeOver: map[string]string{}}
	switch m := d["match"].(type) {
	case string:
		for _, p := range strings.Split(m, "|") {
			if p != "" {
				r.patterns = append(r.patterns, strings.ToLower(p))
			}
		}
	case []any:
		for _, p := range m {
			r.patterns = append(r.patterns, strings.ToLower(asStr(p)))
		}
	}
	for _, k := range []string{"video", "audio", "image"} {
		v := asStr(d[k])
		if v == "*" {
			r.formats[k] = nil
		} else {
			r.formats[k] = set(v)
		}
	}
	r.ExternalSubs = asBool(d["external_subs"])
	if mo, ok := d["mime"].(map[string]any); ok {
		for k, v := range mo {
			r.mimeOver[k] = asStr(v)
		}
	}
	if v := asStr(d["vcodecs"]); v != "" {
		r.vcodecs = set(v)
	}
	if v := asStr(d["acodecs"]); v != "" {
		r.acodecs = set(v)
	}
	return r
}

func (r *Renderer) Matches(text string) bool {
	t := strings.ToLower(text)
	for _, p := range r.patterns {
		if strings.Contains(t, p) {
			return true
		}
	}
	return false
}

func (r *Renderer) Supports(kind, ext string, meta Meta) bool {
	if f := r.formats[kind]; f != nil && !f[ext] {
		return false
	}
	if kind == "video" && meta != nil {
		if vc := meta.S("vcodec"); vc != "" && r.vcodecs != nil && !r.vcodecs[vc] {
			return false
		}
		if ac := meta.S("acodec"); ac != "" && r.acodecs != nil && !r.acodecs[ac] {
			return false
		}
	}
	return true
}

// VideoOK: the video track can pass through unchanged (only the audio gets converted).
func (r *Renderer) VideoOK(meta Meta) bool {
	vc := meta.S("vcodec")
	return (vc == "h264" || vc == "hevc" || vc == "mpeg2video") && (r.vcodecs == nil || r.vcodecs[vc])
}

func (r *Renderer) Mime(ext string) string {
	if m := r.mimeOver[ext]; m != "" {
		return m
	}
	for _, m := range []map[string]string{VIDEO, AUDIO, IMAGE} {
		if v := m[ext]; v != "" {
			return v
		}
	}
	return ""
}

type seenRenderer struct {
	renderer *Renderer
	ua       string
	seen     time.Time
}

type RendererRegistry struct {
	cfg      *Config
	mu       sync.Mutex
	byIP     map[string]*seenRenderer
	localIPs map[string]bool
	profiles []*Renderer
	generic  *Renderer
	vlc      *Renderer
}

func NewRendererRegistry(cfg *Config) *RendererRegistry {
	g := &RendererRegistry{cfg: cfg, byIP: map[string]*seenRenderer{},
		localIPs: map[string]bool{"127.0.0.1": true, "::1": true}}
	for _, d := range cfg.List("renderers") {
		if m, ok := d.(map[string]any); ok {
			g.profiles = append(g.profiles, NewRenderer(m))
		}
	}
	n := len(g.profiles)
	for _, d := range BUILTIN_RENDERERS {
		g.profiles = append(g.profiles, NewRenderer(d))
	}
	g.vlc = g.profiles[n]
	g.generic = g.profiles[len(g.profiles)-1]
	return g
}

func (g *RendererRegistry) Profile(name string) *Renderer {
	for _, r := range g.profiles {
		if r.Name == name {
			return r
		}
	}
	return nil
}

func (g *RendererRegistry) SetOverride(ip, name string) {
	ov := g.cfg.Snapshot()["renderer_overrides"].(map[string]any)
	if name != "" {
		ov[ip] = name
	} else {
		delete(ov, ip)
	}
	g.cfg.Set("renderer_overrides", ov)
	g.mu.Lock()
	if cur := g.byIP[ip]; cur != nil && name == "" {
		cur.renderer = g.generic // detected again on the next request
	}
	g.mu.Unlock()
}

func (g *RendererRegistry) Detect(ip string, header func(string) string) *Renderer {
	var parts []string
	for _, h := range []string{"User-Agent", "X-AV-Client-Info", "X-AV-Physical-Unit-Info", "FriendlyName.dlna.org"} {
		parts = append(parts, header(h))
	}
	text := strings.TrimSpace(strings.Join(parts, " "))
	if len(text) > 200 {
		text = text[:200]
	}
	forced := g.Profile(asStr(g.cfg.Map("renderer_overrides")[ip]))
	if forced == nil && g.localIPs[ip] {
		forced = g.vlc // eigener Rechner = VLC
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	cur := g.byIP[ip]
	if forced != nil {
		if cur == nil {
			cur = &seenRenderer{ua: text}
		}
		if text != "" {
			cur.ua = text
		}
		cur.renderer, cur.seen = forced, time.Now()
		g.byIP[ip] = cur
		return forced
	}
	if text != "" {
		for _, r := range g.profiles[:len(g.profiles)-1] {
			if r.Matches(text) {
				if cur == nil || cur.renderer != r {
					logf("INFO", "Renderer detected: %s (%s)", r.Name, ip)
				}
				cur = &seenRenderer{renderer: r, ua: text}
				break
			}
		}
	}
	if cur == nil {
		cur = &seenRenderer{renderer: g.generic, ua: text}
	}
	cur.seen = time.Now()
	g.byIP[ip] = cur
	return cur.renderer
}

func (g *RendererRegistry) Snapshot() []map[string]any {
	ov := g.cfg.Map("renderer_overrides")
	g.mu.Lock()
	ips := sortedKeys(g.byIP)
	var out []map[string]any
	known := map[string]bool{}
	for _, ip := range ips {
		v := g.byIP[ip]
		_, forced := ov[ip]
		out = append(out, map[string]any{"ip": ip, "name": v.renderer.Name, "ua": v.ua,
			"seen": float64(v.seen.UnixNano()) / 1e9, "forced": forced})
		known[ip] = true
	}
	g.mu.Unlock()
	for _, ip := range sortedKeys(ov) {
		if !known[ip] {
			out = append(out, map[string]any{"ip": ip, "name": asStr(ov[ip]), "ua": "", "seen": 0, "forced": true})
		}
	}
	if out == nil {
		out = []map[string]any{}
	}
	return out
}

// --------------------------------------------------------------------------- //
// VLC-Anbindung
// --------------------------------------------------------------------------- //

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func findVLC(cfg *Config) string {
	if p := cfg.Str("vlc_path"); p != "" && exists(p) {
		return p
	}
	var cands []string
	home, _ := os.UserHomeDir()
	switch runtime.GOOS {
	case "darwin":
		cands = []string{"/Applications/VLC.app/Contents/MacOS/VLC", filepath.Join(home, "Applications/VLC.app/Contents/MacOS/VLC")}
	case "windows":
		for _, env := range []string{"ProgramFiles", "ProgramFiles(x86)"} {
			if v := os.Getenv(env); v != "" {
				cands = append(cands, filepath.Join(v, "VideoLAN", "VLC", "vlc.exe"))
			}
		}
	}
	for _, c := range cands {
		if exists(c) {
			return c
		}
	}
	for _, n := range []string{"cvlc", "vlc"} {
		if p, err := exec.LookPath(n); err == nil {
			return p
		}
	}
	return ""
}

func vlcBaseArgs(vlc string) []string {
	args := []string{vlc, "-I", "dummy", "--quiet", "--no-video-title-show", "--no-sub-autodetect-file",
		"--no-stats", "--no-media-library"}
	if runtime.GOOS == "windows" {
		args = append(args[:3], append([]string{"--dummy-quiet"}, args[3:]...)...)
	}
	return args
}

// command builds a process without a console window (Windows) and without stdin.
func command(args ...string) *exec.Cmd {
	c := exec.Command(args[0], args[1:]...)
	hideWindow(c)
	return c
}

// --------------------------------------------------------------------------- //
// Trash
// --------------------------------------------------------------------------- //

func mountPoint(p string) string {
	p, _ = filepath.Abs(p)
	st, err := os.Stat(p)
	if err != nil {
		return p
	}
	dev := devOf(st)
	for {
		parent := filepath.Dir(p)
		if parent == p {
			return p
		}
		ps, err := os.Stat(parent)
		if err != nil || devOf(ps) != dev {
			return p
		}
		p = parent
	}
}

func uniquePath(target string) string {
	if !exists(target) {
		return target
	}
	ext := filepath.Ext(target)
	base := strings.TrimSuffix(target, ext)
	for n := 2; ; n++ {
		c := fmt.Sprintf("%s (%d)%s", base, n, ext)
		if !exists(c) {
			return c
		}
	}
}

// moveToTrash moves a file to the system trash.
func moveToTrash(path string) error {
	switch runtime.GOOS {
	case "windows":
		ps := "Add-Type -AssemblyName Microsoft.VisualBasic;" +
			"[Microsoft.VisualBasic.FileIO.FileSystem]::DeleteFile('" + strings.ReplaceAll(path, "'", "''") +
			"','OnlyErrorDialogs','SendToRecycleBin')"
		return runTimeout(60*time.Second, "powershell", "-NoProfile", "-NonInteractive", "-Command", ps)
	case "darwin":
		// ~/.Trash is locked by privacy protection (TCC), so let Finder move it ("Put Back" keeps working)
		c := command("osascript", "-e", "on run argv",
			"-e", `tell application "Finder" to delete (POSIX file (item 1 of argv) as alias)`, "-e", "end run", path)
		out, err := c.CombinedOutput()
		if err != nil {
			msg := strings.TrimSpace(string(out))
			if msg == "" {
				msg = "trash not reachable"
			}
			return fmt.Errorf("Finder: %s", msg)
		}
		return nil
	}
	home, _ := os.UserHomeDir()
	ps, err := os.Stat(path)
	if err != nil {
		return err
	}
	hs, _ := os.Stat(home)
	var troot string
	if hs != nil && devOf(ps) == devOf(hs) {
		xdg := os.Getenv("XDG_DATA_HOME")
		if xdg == "" {
			xdg = filepath.Join(home, ".local", "share")
		}
		troot = filepath.Join(xdg, "Trash")
	} else {
		troot = filepath.Join(mountPoint(path), fmt.Sprintf(".Trash-%d", os.Getuid()))
	}
	files, info := filepath.Join(troot, "files"), filepath.Join(troot, "info")
	os.MkdirAll(files, 0o700)
	os.MkdirAll(info, 0o700)
	target := uniquePath(filepath.Join(files, filepath.Base(path)))
	ti := fmt.Sprintf("[Trash Info]\nPath=%s\nDeletionDate=%s\n",
		(&url.URL{Path: path}).EscapedPath(), time.Now().Format("2006-01-02T15:04:05"))
	if err := os.WriteFile(filepath.Join(info, filepath.Base(target)+".trashinfo"), []byte(ti), 0o600); err != nil {
		return err
	}
	return os.Rename(path, target)
}

func runTimeout(d time.Duration, args ...string) error {
	c := command(args...)
	if err := c.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	select {
	case err := <-done:
		return err
	case <-time.After(d):
		c.Process.Kill()
		return fmt.Errorf("%s: timed out", args[0])
	}
}
