package main

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// --------------------------------------------------------------------------- //
// Series/movie detection, photo dates
// --------------------------------------------------------------------------- //

var MONTHS = []string{"January", "February", "March", "April", "May", "June", "July", "August", "September",
	"October", "November", "December"}

var (
	episodeRe   = regexp.MustCompile(`(?i)(?:^|[\s._\-\[(])(s(\d{1,2})[\s._-]?e(\d{1,3})(?:-?e\d{1,3})?|(\d{1,2})x(\d{2,3}))(?:$|[\s._\-\])])`)
	seasonDirRe = regexp.MustCompile(`(?i)^(?:season|staffel|series|s)[\s._-]*\d{1,2}$`)
	releaseRe   = regexp.MustCompile(`(?i)[\s._\-\[(](?:2160p|1080p|1080i|720p|576p|480p|4k|uhd|hdr|bluray|blu-ray|bdrip|brrip|web-?dl|webrip|hdtv|dvdrip|x264|x265|h\.?264|h\.?265|hevc|xvid|german|deutsch|dl|ac3|dts|remux|proper|repack|extended|unrated)\b.*$`)
	yearRe      = regexp.MustCompile(`[\s._(\[]((?:19|20)\d{2})(?:$|[\s._)\]])`)
	dotsRe      = regexp.MustCompile(`[._]+`)
	spacesRe    = regexp.MustCompile(`\s+`)
	exifRe      = regexp.MustCompile(`((?:19|20)\d\d):(0[1-9]|1[0-2]):[0-3]\d [0-2]\d:[0-5]\d:[0-5]\d`)
)

func cleanName(s string) string {
	s = spacesRe.ReplaceAllString(dotsRe.ReplaceAllString(s, " "), " ")
	return strings.Trim(s, " -[](){}")
}

func stem(p string) string { b := filepath.Base(p); return strings.TrimSuffix(b, filepath.Ext(b)) }

// removeYears removes years like a regex with lookahead would: only the year group and its leading
// separator are removed, the trailing separator stays.
func removeYears(s string) string {
	for {
		m := yearRe.FindStringSubmatchIndex(s)
		if m == nil {
			return s
		}
		s = s[:m[0]] + s[m[3]:]
	}
}

type episode struct {
	show        string
	season, num int
	title       string
}

func parseEpisode(path, root string) *episode {
	st := stem(path)
	m := episodeRe.FindStringSubmatchIndex(st)
	if m == nil {
		return nil
	}
	g := func(i int) string {
		if m[2*i] < 0 {
			return ""
		}
		return st[m[2*i]:m[2*i+1]]
	}
	season, _ := strconv.Atoi(firstNonEmpty(g(2), g(4)))
	num, _ := strconv.Atoi(firstNonEmpty(g(3), g(5)))
	end := m[3] // end of the episode token; the separator after it belongs to the title
	show := cleanName(removeYears(st[:m[0]]))
	eptitle := cleanName(releaseRe.ReplaceAllString(st[end:], ""))
	if show == "" {
		d := filepath.Dir(path)
		for d != "" && d != root && len(d) > len(root) {
			name := filepath.Base(d)
			if !seasonDirRe.MatchString(name) {
				show = cleanName(name)
				break
			}
			d = filepath.Dir(d)
		}
	}
	if show == "" {
		show = "Unknown series"
	}
	return &episode{show, season, num, eptitle}
}

func movieTitle(path string) string {
	st := stem(path)
	y := yearRe.FindStringSubmatchIndex(st)
	name := releaseRe.ReplaceAllString(st, "")
	if y != nil {
		name = st[:y[0]]
	}
	name = cleanName(releaseRe.ReplaceAllString(name, ""))
	if name == "" {
		name = cleanName(st)
	}
	if y != nil {
		return name + " (" + st[y[2]:y[3]] + ")"
	}
	return name
}

// exifYearMonth reads the capture date from JPEG/TIFF/HEIC (file head only).
func exifYearMonth(path string) (int, int, bool) {
	if !contains([]string{"jpg", "jpeg", "tif", "tiff", "heic", "heif", "dng", "cr2", "nef", "arw"}, extOf(path)) {
		return 0, 0, false
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, false
	}
	defer f.Close()
	head := make([]byte, 256*1024)
	n, _ := f.Read(head)
	m := exifRe.FindSubmatch(head[:n])
	if m == nil {
		return 0, 0, false
	}
	y, _ := strconv.Atoi(string(m[1]))
	mo, _ := strconv.Atoi(string(m[2]))
	return y, mo, true
}

// --------------------------------------------------------------------------- //
// Walking folders
// --------------------------------------------------------------------------- //

func skipDir(name string, hash bool) bool {
	return strings.HasPrefix(name, ".") || strings.HasPrefix(name, "@eaDir") || strings.HasPrefix(name, "$RECYCLE") ||
		(hash && strings.HasPrefix(name, "#"))
}

// walkDirs calls onDir for every folder (top-down, sorted like os.walk is not; order does not matter here).
func walkDirs(root string, hash bool, onDir func(dir string, ents []os.DirEntry) bool) {
	ents, err := os.ReadDir(root)
	if err != nil {
		onDir(root, nil)
		return
	}
	if !onDir(root, ents) {
		return
	}
	for _, e := range ents {
		if e.IsDir() && !skipDir(e.Name(), hash) {
			walkDirs(filepath.Join(root, e.Name()), hash, onDir)
		}
	}
}

// walkMedia calls fn for every media file below root.
func walkMedia(root string, hash bool, fn func(p string, st os.FileInfo)) {
	walkDirs(root, hash, func(dir string, ents []os.DirEntry) bool {
		for _, e := range ents {
			if e.IsDir() || mediaKind(e.Name()) == "" {
				continue
			}
			p := filepath.Join(dir, e.Name())
			if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
				fn(p, st)
			}
		}
		return true
	})
}

// --------------------------------------------------------------------------- //
// Library entries
// --------------------------------------------------------------------------- //

type Entry struct {
	ID, Parent, Title string
	Container         bool
	Count             int
	Cls, Cover        string
	Kind, Path        string
	Size              int64
	Mtime             float64
	Variant           string
	Subs              []string
	Deletable         bool
	Meta              Meta
	Watch             string
	Progress          float64
	URL, Mime         string
}

type Share struct {
	Path, Name, Key string
	Exists          bool
}

type ScanMedia struct {
	Name, Kind string
	Size       int64
	Mtime      float64
}

type Scan struct {
	Path              string
	Dirs, Subs, Lists []string
	Media             []ScanMedia
	Cover             string
}

type idxEntry struct {
	Path, Key, Rel, Root, Kind string
	Size                       int64
	Mtime                      float64
	LibTitle, LibFull          string
}

type series struct {
	name    string
	seasons map[int][]*seasonEp
}

type seasonEp struct {
	num int
	e   *idxEntry
}

type groups struct {
	videos, movies, photos []*idxEntry
	series                 map[string]*series
	years                  map[int]map[int][]*idxEntry
}

type music struct {
	a, l, g map[string][]audioTrack
	all     []audioTrack
}

type Library struct {
	cfg   *Config
	Meta  *MetaStore
	Watch *WatchStore

	mu        sync.Mutex
	cache     map[string]scanCache
	updateID  atomic.Int64
	recentTS  time.Time
	recentV   [][2]string
	recentBsy atomic.Bool

	musicVer int64
	musicV   *music

	idxMu   sync.Mutex
	idxTS   time.Time
	idxUID  int64
	idx     []*idxEntry
	idxBusy sync.Mutex
	groupsK [2]int64
	groupsV *groups
	idxGen  int64

	photoDates sync.Map
	realdirs   sync.Map
	realCount  atomic.Int64
	warned     sync.Map
	ScanErrors sync.Map

	sharesMu  sync.Mutex
	sharesSig string
	sharesTS  time.Time
	sharesV   []Share
}

type scanCache struct {
	mt  int64
	res *Scan
}

func NewLibrary(cfg *Config) *Library {
	l := &Library{cfg: cfg, cache: map[string]scanCache{}}
	l.updateID.Store(1)
	return l
}

// ---- Shares ----

// Shares is cached for 10 s: realpath/isdir cost several syscalls each on external drives.
func (l *Library) Shares() []Share {
	b, _ := json.Marshal(l.cfg.Get("shares"))
	sig := string(b)
	l.sharesMu.Lock()
	defer l.sharesMu.Unlock()
	if l.sharesSig == sig && time.Since(l.sharesTS) < 10*time.Second {
		return append([]Share(nil), l.sharesV...)
	}
	var out []Share
	for _, s := range l.cfg.List("shares") {
		var sh Share
		switch v := s.(type) {
		case string:
			sh.Path = v
		case map[string]any:
			sh.Path, sh.Name = asStr(v["path"]), asStr(v["name"])
		default:
			continue
		}
		sh.Path = realPath(expandUser(sh.Path))
		if sh.Name == "" {
			sh.Name = filepath.Base(sh.Path)
		}
		h := sha1.Sum([]byte(sh.Path))
		sh.Key = hex.EncodeToString(h[:])[:8]
		st, err := os.Stat(sh.Path)
		sh.Exists = err == nil && st.IsDir()
		out = append(out, sh)
	}
	l.sharesSig, l.sharesTS, l.sharesV = sig, time.Now(), out
	return append([]Share(nil), out...)
}

func expandUser(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		h, _ := os.UserHomeDir()
		return filepath.Join(h, p[1:])
	}
	return p
}

// realPath resolves symlinks; for missing paths it resolves as far as possible, like os.path.realpath.
func realPath(p string) string {
	p, _ = filepath.Abs(p)
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	dir, base := filepath.Split(p)
	dir = filepath.Clean(dir)
	if dir == p {
		return p
	}
	return filepath.Join(realPath(dir), base)
}

func (l *Library) Share(key string) *Share {
	for _, s := range l.Shares() {
		if s.Key == key {
			return &s
		}
	}
	return nil
}

func (l *Library) AbsPath(key, rel string) string {
	s := l.Share(key)
	if s == nil {
		return ""
	}
	root := s.Path
	p := root
	if rel != "" {
		p = realPath(filepath.Join(root, rel))
	}
	if p != root && !strings.HasPrefix(p, strings.TrimRight(root, string(os.PathSeparator))+string(os.PathSeparator)) {
		return ""
	}
	return p
}

// Locate maps an absolute path to (share key, rel) if it lies inside a share.
func (l *Library) Locate(path string) (string, string, bool) {
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		path = realPath(path)
	} else {
		d, name := filepath.Split(path)
		d = filepath.Clean(d)
		rd, ok := l.realdirs.Load(d)
		if !ok {
			if l.realCount.Add(1) > 20000 {
				l.realdirs.Range(func(k, _ any) bool { l.realdirs.Delete(k); return true })
				l.realCount.Store(0)
			}
			rd = realPath(d)
			l.realdirs.Store(d, rd)
		}
		path = filepath.Join(rd.(string), name)
	}
	sep := string(os.PathSeparator)
	for _, s := range l.Shares() {
		root := strings.TrimRight(s.Path, sep)
		if path == root {
			return s.Key, "", true
		}
		if strings.HasPrefix(path, root+sep) {
			rel, _ := filepath.Rel(root, path)
			return s.Key, rel, true
		}
	}
	return "", "", false
}

func (l *Library) Bump() int64 {
	l.mu.Lock()
	l.cache = map[string]scanCache{}
	l.mu.Unlock()
	l.realdirs.Range(func(k, _ any) bool { l.realdirs.Delete(k); return true })
	l.recentTS = time.Time{}
	return l.updateID.Add(1)
}

func (l *Library) UpdateID() int64 { return l.updateID.Load() }

// ---- Folder scan with cache ----

func (l *Library) Scan(d string) *Scan {
	st, err := os.Stat(d)
	if err != nil {
		return nil
	}
	mt := st.ModTime().UnixNano()
	l.mu.Lock()
	if c, ok := l.cache[d]; ok && c.mt == mt {
		l.mu.Unlock()
		return c.res
	}
	l.mu.Unlock()
	ents, err := os.ReadDir(d)
	if err != nil {
		// e.g. macOS denies access to an external drive -> show it instead of an empty list
		if t, ok := l.warned.Load(d); !ok || time.Since(t.(time.Time)) > 10*time.Minute {
			l.warned.Store(d, time.Now())
			logf("WARNING", "Folder not readable: %s (%v)", d, err)
		}
		l.ScanErrors.Store(d, err.Error())
		return nil
	}
	l.ScanErrors.Delete(d)
	res := &Scan{Path: d}
	var covers []string
	for _, e := range ents {
		n := e.Name()
		if skipDir(n, false) || n == "System Volume Information" {
			continue
		}
		info, err := os.Stat(filepath.Join(d, n)) // follows symlinks like os.scandir's is_dir()
		if err != nil {
			continue
		}
		if info.IsDir() {
			res.Dirs = append(res.Dirs, n)
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		x := extOf(n)
		switch {
		case SUBS[x] != "":
			res.Subs = append(res.Subs, n)
		case contains(PLAYLIST_EXT, x):
			res.Lists = append(res.Lists, n)
		default:
			if k := mediaKind(n); k != "" {
				res.Media = append(res.Media, ScanMedia{n, k, info.Size(), mtimeOf(info)})
				if contains(COVER_NAMES, strings.ToLower(n)) {
					covers = append(covers, n)
				}
			}
		}
	}
	sort.Slice(res.Dirs, func(i, j int) bool { return naturalLess(res.Dirs[i], res.Dirs[j]) })
	sort.SliceStable(res.Media, func(i, j int) bool { return naturalLess(stem(res.Media[i].Name), stem(res.Media[j].Name)) })
	sort.Slice(res.Lists, func(i, j int) bool { return naturalLess(res.Lists[i], res.Lists[j]) })
	sort.Strings(res.Subs)
	if len(covers) > 0 {
		res.Cover = filepath.Join(d, covers[0])
	}
	l.mu.Lock()
	if len(l.cache) > 5000 {
		l.cache = map[string]scanCache{}
	}
	l.cache[d] = scanCache{mt, res}
	l.mu.Unlock()
	return res
}

func (l *Library) Sidecars(path string, sc *Scan) []string {
	d, name := filepath.Split(path)
	d = filepath.Clean(d)
	if sc == nil {
		sc = l.Scan(d)
	}
	if sc == nil {
		return nil
	}
	st := strings.TrimSuffix(name, filepath.Ext(name))
	var out []string
	for _, s := range sc.Subs {
		if strings.HasPrefix(s, st+".") || strings.TrimSuffix(s, filepath.Ext(s)) == st {
			out = append(out, filepath.Join(d, s))
		}
	}
	return out
}

// ---- Entries ----

func (l *Library) TitleFor(name string) string {
	if l.cfg.Bool("hide_extensions") {
		return strings.TrimSuffix(name, filepath.Ext(name))
	}
	return name
}

func container(oid, parent, title string, count int) *Entry {
	return &Entry{ID: oid, Parent: parent, Title: title, Container: true, Count: count, Cls: "object.container.storageFolder"}
}

func containerC(oid, parent, title string, count int, cls string) *Entry {
	e := container(oid, parent, title, count)
	e.Cls = cls
	return e
}

func scanCover(sc *Scan) string {
	if sc == nil {
		return ""
	}
	return sc.Cover
}

// Item builds a file entry; size<0 means "stat it".
func (l *Library) Item(oid, parent, path, title string, size int64, mtime float64, variant string, sc *Scan) *Entry {
	kind := mediaKind(path)
	if size < 0 {
		st, err := os.Stat(path)
		if err != nil {
			return nil
		}
		size, mtime = st.Size(), mtimeOf(st)
	}
	if sc == nil {
		sc = l.Scan(filepath.Dir(path))
	}
	e := &Entry{ID: oid, Parent: parent, Kind: kind, Path: path, Title: title, Size: size, Mtime: mtime,
		Variant: variant}
	if title == "" {
		e.Title = l.TitleFor(filepath.Base(path))
	}
	if kind == "video" {
		e.Subs = l.Sidecars(path, sc)
	}
	if sc != nil && kind == "audio" {
		e.Cover = sc.Cover
	}
	_, _, e.Deletable = l.Locate(path)
	e.Meta = Meta{}
	if l.Meta != nil {
		e.Meta = l.Meta.Get(path, size, mtime, true)
	}
	if kind == "audio" && e.Meta.S("title") != "" && l.cfg.Bool("music_tag_titles") && title == "" {
		e.Title = e.Meta.S("title")
	}
	if l.Watch != nil && (kind == "video" || kind == "audio") {
		w, _ := l.Watch.Get(path)
		e.Watch, e.Progress = l.Watch.State(path), w.Progress
		if e.Watch == "watched" && l.cfg.Bool("mark_watched") && kind == "video" && variant == "" {
			e.Title = "✓ " + e.Title
		}
	}
	return e
}

func resumeTitle(sec int, title string) string {
	return "▶ Resume from " + fmtClock(sec) + " - " + title
}

// resumeItem: "Resume from 23:15" for started videos.
func (l *Library) resumeItem(e *Entry) *Entry {
	if !l.cfg.Bool("show_resume") || l.Watch == nil || e.Container || e.Kind != "video" || e.Variant != "" ||
		e.Watch != "started" {
		return nil
	}
	dur := e.Meta.F("duration")
	sec := int(e.Progress*dur) - 10
	key, rel, ok := l.Locate(e.Path)
	if dur == 0 || sec < 30 || !ok {
		return nil
	}
	r := *e
	r.ID = makeID("RS", key, rel, strconv.Itoa(sec), e.Parent)
	r.Variant = "resume:" + strconv.Itoa(sec)
	r.Title = resumeTitle(sec, e.Title)
	r.Deletable = false
	return &r
}

func (l *Library) withResume(items []*Entry) []*Entry {
	if !l.cfg.Bool("show_resume") {
		return items
	}
	out := make([]*Entry, 0, len(items))
	for _, e := range items {
		if r := l.resumeItem(e); r != nil {
			out = append(out, r)
		}
		out = append(out, e)
	}
	return out
}

func streamItem(oid, parent, title, u string) *Entry {
	p := u
	if pu, err := url.Parse(u); err == nil {
		p = pu.Path
	}
	kind, mime := mediaKind(p), "audio/mpeg"
	if kind != "" {
		mime = mimeOf(p)
	} else {
		kind = "audio"
	}
	return &Entry{ID: oid, Parent: parent, Kind: kind, Title: title, URL: u, Mime: mime}
}

// ---- Playlists ----

var schemeRe = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*://`)
var winDriveRe = regexp.MustCompile(`^/[A-Za-z]:`)

type m3uEntry struct{ title, target string }

func readM3U(path string) []m3uEntry {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	raw = []byte(strings.TrimPrefix(string(raw), "\ufeff"))
	text := string(raw)
	if !utf8.Valid(raw) {
		r := make([]rune, len(raw)) // Latin-1: every byte is one code point
		for i, c := range raw {
			r[i] = rune(c)
		}
		text = string(r)
	}
	var out []m3uEntry
	title := ""
	base := filepath.Dir(path)
	for _, line := range strings.FieldsFunc(text, func(r rune) bool { return r == '\n' || r == '\r' }) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#EXTINF") {
			title = ""
			if _, t, ok := strings.Cut(line, ","); ok {
				title = strings.TrimSpace(t)
			}
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		var target string
		switch {
		case strings.HasPrefix(strings.ToLower(line), "file://"):
			u, err := url.Parse(line)
			if err != nil {
				continue
			}
			target = u.Path
			if winDriveRe.MatchString(target) {
				target = target[1:]
			}
		case schemeRe.MatchString(line):
			target = line
		default:
			target = filepath.Clean(filepath.Join(base, line))
		}
		out = append(out, m3uEntry{title, target})
		title = ""
	}
	return out
}

func (l *Library) playlistEntries(oid, m3u string, idParts []string) []*Entry {
	var out []*Entry
	for i, e := range readM3U(m3u) {
		eid := makeID("M", append(append([]string{}, idParts...), strconv.Itoa(i))...)
		if strings.Contains(e.target, "://") {
			out = append(out, streamItem(eid, oid, firstNonEmpty(e.title, e.target), e.target))
		} else if mediaKind(e.target) != "" && isFile(e.target) {
			if it := l.Item(eid, oid, e.target, e.title, -1, 0, "", nil); it != nil {
				out = append(out, it)
			}
		}
	}
	return out
}

func isFile(p string) bool { st, err := os.Stat(p); return err == nil && st.Mode().IsRegular() }
func isDir(p string) bool  { st, err := os.Stat(p); return err == nil && st.IsDir() }

func (l *Library) playlistPath(parts []string) (string, string) {
	if len(parts) > 0 && parts[0] == "P" {
		return PLAYLIST_FILE, "P"
	}
	if len(parts) >= 3 && parts[0] == "L" {
		return l.AbsPath(parts[1], parts[2]), makeID("L", parts[1], parts[2])
	}
	return "", ""
}

// ---- Recently added ----

func (l *Library) Recent() [][2]string {
	if time.Since(l.recentTS) > 5*time.Minute && l.recentBsy.CompareAndSwap(false, true) {
		go l.computeRecent()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.recentV
}

func (l *Library) computeRecent() {
	defer l.recentBsy.Store(false)
	type f struct {
		mt       float64
		key, rel string
	}
	var found []f
	for _, s := range l.Shares() {
		walkMedia(s.Path, false, func(p string, st os.FileInfo) {
			if k := mediaKind(p); (k == "video" || k == "audio") && len(found) < 200000 {
				rel, _ := filepath.Rel(s.Path, p)
				found = append(found, f{mtimeOf(st), s.Key, rel})
			}
		})
	}
	sort.Slice(found, func(i, j int) bool { return found[i].mt > found[j].mt })
	n := min(l.cfg.Int("recent_count"), len(found))
	out := make([][2]string, n)
	for i := 0; i < n; i++ {
		out[i] = [2]string{found[i].key, found[i].rel}
	}
	l.mu.Lock()
	l.recentV, l.recentTS = out, time.Now()
	l.mu.Unlock()
}

// ---- Browse ----

func (l *Library) rootChildren() []*Entry {
	var out []*Entry
	for _, s := range l.Shares() {
		if !s.Exists {
			continue
		}
		sc := l.Scan(s.Path)
		c := container(makeID("S", s.Key, ""), "0", s.Name, l.count(sc))
		c.Cover = scanCover(sc)
		out = append(out, c)
	}
	hasShares := len(l.cfg.List("shares")) > 0
	if l.cfg.Bool("show_recent") && hasShares {
		out = append(out, container("R", "0", "Recently added", len(l.Recent())))
	}
	if exists(PLAYLIST_FILE) {
		out = append(out, containerC("P", "0", "VLC playlist", len(readM3U(PLAYLIST_FILE)), "object.container.playlistContainer"))
	}
	if ws := l.cfg.List("web_streams"); len(ws) > 0 {
		out = append(out, container("W", "0", "Web streams", len(ws)))
	}
	if l.cfg.Bool("show_media_library") && hasShares {
		out = append([]*Entry{container("ML", "0", "Media library", len(l.libChildren("ML")))}, out...)
	} else if l.cfg.Bool("show_music_library") && len(l.Music().all) > 0 {
		out = append(out, container("MU", "0", "Music", 4))
	}
	return out
}

// ---- Media library (movies, series, watch status, photos) ----

// MediaIndex lists all media files of the shares. Kept fresh in the background; sync waits for it.
func (l *Library) MediaIndex(sync bool) []*idxEntry {
	l.idxMu.Lock()
	ts, uid, items := l.idxTS, l.idxUID, l.idx
	l.idxMu.Unlock()
	stale := items == nil || uid != l.UpdateID() || time.Since(ts) > 5*time.Minute
	if stale {
		if sync {
			l.idxBusy.Lock()
			l.buildIndex()
		} else if l.idxBusy.TryLock() {
			if items == nil {
				l.buildIndex()
			} else {
				go l.buildIndex()
			}
		}
	}
	l.idxMu.Lock()
	defer l.idxMu.Unlock()
	return l.idx
}

// DirSignature fingerprints all folders (path + mtime). New, deleted or renamed files change their
// folder's mtime; costs one folder walk without stat-ing files.
func (l *Library) DirSignature() string {
	h := sha1.New()
	for _, s := range l.Shares() {
		if !s.Exists {
			continue
		}
		walkDirs(s.Path, true, func(dir string, _ []os.DirEntry) bool {
			if st, err := os.Stat(dir); err == nil {
				h.Write([]byte(dir + " " + strconv.FormatInt(st.ModTime().UnixNano(), 10) + "\n"))
			}
			return true
		})
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func (l *Library) buildIndex() {
	defer l.idxBusy.Unlock()
	uid := l.UpdateID()
	out := []*idxEntry{}
	for _, s := range l.Shares() {
		if !s.Exists {
			continue
		}
		walkMedia(s.Path, true, func(p string, st os.FileInfo) {
			if len(out) > 300000 {
				return
			}
			rel, _ := filepath.Rel(s.Path, p)
			out = append(out, &idxEntry{Path: p, Key: s.Key, Rel: rel, Root: s.Path, Kind: mediaKind(p),
				Size: st.Size(), Mtime: mtimeOf(st)})
		})
	}
	l.idxMu.Lock()
	l.idxTS, l.idxUID, l.idx = time.Now(), uid, out
	l.idxGen++
	l.idxMu.Unlock()
}

func (l *Library) libraryGroups() *groups {
	idx := l.MediaIndex(false)
	l.idxMu.Lock()
	gen := l.idxGen
	l.idxMu.Unlock()
	var mv int64
	if l.Meta != nil {
		mv = l.Meta.version.Load()
	}
	key := [2]int64{gen, mv}
	l.mu.Lock()
	if l.groupsV != nil && l.groupsK == key {
		g := l.groupsV
		l.mu.Unlock()
		return g
	}
	l.mu.Unlock()
	g := &groups{series: map[string]*series{}, years: map[int]map[int][]*idxEntry{}}
	for _, e := range idx {
		switch e.Kind {
		case "video":
			g.videos = append(g.videos, e)
			if ep := parseEpisode(e.Path, e.Root); ep != nil {
				t := ""
				if ep.title != "" {
					t = " - " + ep.title
				}
				e.LibTitle = sprintf("S%02dE%02d%s", ep.season, ep.num, t)
				e.LibFull = sprintf("%s S%02dE%02d%s", ep.show, ep.season, ep.num, t)
				k := strings.ToLower(ep.show)
				sh := g.series[k]
				if sh == nil {
					sh = &series{name: ep.show, seasons: map[int][]*seasonEp{}}
					g.series[k] = sh
				}
				sh.seasons[ep.season] = append(sh.seasons[ep.season], &seasonEp{ep.num, e})
			} else {
				e.LibTitle = movieTitle(e.Path)
				g.movies = append(g.movies, e)
			}
		case "image":
			y, m := l.photoDate(e)
			e.LibTitle = stem(e.Path)
			g.photos = append(g.photos, e)
			if g.years[y] == nil {
				g.years[y] = map[int][]*idxEntry{}
			}
			g.years[y][m] = append(g.years[y][m], e)
		}
	}
	tless := func(a, b *idxEntry) bool { return naturalLess(a.LibTitle, b.LibTitle) }
	sort.SliceStable(g.videos, func(i, j int) bool { return tless(g.videos[i], g.videos[j]) })
	sort.SliceStable(g.movies, func(i, j int) bool { return tless(g.movies[i], g.movies[j]) })
	for _, sh := range g.series {
		for _, lst := range sh.seasons {
			sort.SliceStable(lst, func(i, j int) bool {
				if lst[i].num != lst[j].num {
					return lst[i].num < lst[j].num
				}
				return naturalLess(lst[i].e.Path, lst[j].e.Path)
			})
		}
	}
	sort.SliceStable(g.photos, func(i, j int) bool { return g.photos[i].Mtime > g.photos[j].Mtime })
	for _, months := range g.years {
		for _, lst := range months {
			sort.SliceStable(lst, func(i, j int) bool { return lst[i].Mtime < lst[j].Mtime })
		}
	}
	l.mu.Lock()
	l.groupsK, l.groupsV = key, g
	l.mu.Unlock()
	return g
}

type photoDate struct {
	mtime float64
	y, m  int
}

func (l *Library) photoDate(e *idxEntry) (int, int) {
	if c, ok := l.photoDates.Load(e.Path); ok && c.(photoDate).mtime == e.Mtime {
		return c.(photoDate).y, c.(photoDate).m
	}
	y, m, ok := exifYearMonth(e.Path)
	if !ok {
		t := time.Unix(int64(e.Mtime), 0)
		y, m = t.Year(), int(t.Month())
	}
	l.photoDates.Store(e.Path, photoDate{e.Mtime, y, m})
	return y, m
}

func (l *Library) libItem(parent, path string, e *idxEntry) *Entry {
	var key, rel string
	if e != nil && e.Key != "" {
		key, rel = e.Key, e.Rel
	} else {
		var ok bool
		if key, rel, ok = l.Locate(path); !ok {
			return nil
		}
	}
	if e == nil {
		g := l.libraryGroups()
		for _, x := range append(append([]*idxEntry{}, g.videos...), g.photos...) {
			if x.Path == path {
				e = x
				break
			}
		}
	}
	title := ""
	var size int64 = -1
	var mtime float64
	if e != nil {
		title = firstNonEmpty(e.LibFull, e.LibTitle)
		if strings.HasPrefix(parent, "MS") {
			title = e.LibTitle
		}
		size, mtime = e.Size, e.Mtime
	}
	return l.Item(makeID("Z", parent, key, rel), parent, path, title, size, mtime, "", nil)
}

func (l *Library) libItems(parent string, entries []*idxEntry) []*Entry {
	var out []*Entry
	for _, e := range entries {
		if it := l.libItem(parent, e.Path, e); it != nil {
			out = append(out, it)
		}
	}
	return out
}

var LIB_VIDEO_VIEWS = [][2]string{{"MLvA", "All videos"}, {"MLvF", "Movies"}, {"MLvS", "Series"},
	{"MLvR", "Recently added"}, {"MLvN", "Not watched"}, {"MLvI", "In progress"}, {"MLvW", "Watched"}}

func libTitle(oid string) (string, bool) {
	for _, v := range LIB_VIDEO_VIEWS {
		if v[0] == oid {
			return v[1], true
		}
	}
	t, ok := map[string]string{"ML": "Media library", "MLv": "Videos", "MLp": "Photos", "MLpA": "All photos"}[oid]
	return t, ok
}

func (l *Library) watchFilter(videos []*idxEntry, state string) []*idxEntry {
	var out []*idxEntry
	for _, e := range videos {
		s := "new"
		if l.Watch != nil {
			s = l.Watch.State(e.Path)
		}
		if s == state {
			out = append(out, e)
		}
	}
	if state == "started" {
		sort.SliceStable(out, func(i, j int) bool {
			a, _ := l.Watch.Get(out[i].Path)
			b, _ := l.Watch.Get(out[j].Path)
			return a.Last > b.Last
		})
	}
	return out
}

func (l *Library) libView(cid string, g *groups) []*idxEntry {
	switch cid {
	case "MLvA":
		return g.videos
	case "MLvF":
		return g.movies
	case "MLvR":
		v := append([]*idxEntry{}, g.videos...)
		sort.SliceStable(v, func(i, j int) bool { return v[i].Mtime > v[j].Mtime })
		return v[:min(len(v), l.cfg.Int("recent_count"))]
	case "MLvN":
		return l.watchFilter(g.videos, "new")
	case "MLvI":
		return l.watchFilter(g.videos, "started")
	case "MLvW":
		return l.watchFilter(g.videos, "watched")
	}
	return nil
}

func (l *Library) libViewCount(cid string, g *groups) int {
	if cid == "MLvS" {
		return len(g.series)
	}
	return len(l.libView(cid, g))
}

func sortedSeries(g *groups) []string {
	keys := make([]string, 0, len(g.series))
	for k := range g.series {
		keys = append(keys, k)
	}
	sort.SliceStable(keys, func(i, j int) bool { return naturalLess(g.series[keys[i]].name, g.series[keys[j]].name) })
	return keys
}

func sortedIntKeys[V any](m map[int]V, desc bool) []int {
	keys := make([]int, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	if desc {
		for i, j := 0, len(keys)-1; i < j; i, j = i+1, j-1 {
			keys[i], keys[j] = keys[j], keys[i]
		}
	}
	return keys
}

func (l *Library) libChildren(oid string) []*Entry {
	g := l.libraryGroups()
	switch oid {
	case "ML":
		var out []*Entry
		if len(g.videos) > 0 {
			out = append(out, container("MLv", "ML", "Videos", len(LIB_VIDEO_VIEWS)))
		}
		if l.cfg.Bool("show_music_library") && len(l.Music().all) > 0 {
			out = append(out, container("MU", "ML", "Music", 4))
		}
		if len(g.photos) > 0 {
			out = append(out, container("MLp", "ML", "Photos", 1+len(g.years)))
		}
		return out
	case "MLv":
		var out []*Entry
		for _, v := range LIB_VIDEO_VIEWS {
			out = append(out, container(v[0], "MLv", v[1], l.libViewCount(v[0], g)))
		}
		return out
	case "MLvA", "MLvF", "MLvR", "MLvN", "MLvI", "MLvW":
		return l.libItems(oid, l.libView(oid, g))
	case "MLvS":
		var out []*Entry
		for _, k := range sortedSeries(g) {
			out = append(out, container(makeID("MS", k), oid, g.series[k].name, len(g.series[k].seasons)))
		}
		return out
	case "MLp":
		out := []*Entry{container("MLpA", oid, "All photos", len(g.photos))}
		for _, y := range sortedIntKeys(g.years, true) {
			out = append(out, container(makeID("MP", strconv.Itoa(y)), oid, strconv.Itoa(y), len(g.years[y])))
		}
		return out
	case "MLpA":
		return l.libItems(oid, g.photos)
	}
	p, parts, _ := splitID(oid)
	if p == "MS" && len(parts) > 0 {
		sh := g.series[parts[0]]
		if sh == nil {
			return nil
		}
		if len(parts) == 1 {
			var out []*Entry
			for _, n := range sortedIntKeys(sh.seasons, false) {
				out = append(out, container(makeID("MS", parts[0], strconv.Itoa(n)), oid, sprintf("Season %d", n), len(sh.seasons[n])))
			}
			return out
		}
		n, err := strconv.Atoi(parts[1])
		if err != nil {
			return nil
		}
		var eps []*idxEntry
		for _, x := range sh.seasons[n] {
			eps = append(eps, x.e)
		}
		return l.libItems(oid, eps)
	}
	if p == "MP" && len(parts) > 0 {
		y, err := strconv.Atoi(parts[0])
		if err != nil {
			return nil
		}
		months := g.years[y]
		if len(parts) == 1 {
			var out []*Entry
			for _, m := range sortedIntKeys(months, false) {
				out = append(out, containerC(makeID("MP", strconv.Itoa(y), strconv.Itoa(m)), oid,
					sprintf("%s %d", MONTHS[m-1], y), len(months[m]), "object.container.album.photoAlbum"))
			}
			return out
		}
		m, err := strconv.Atoi(parts[1])
		if err != nil {
			return nil
		}
		return l.libItems(oid, months[m])
	}
	return nil
}

func (l *Library) libGet(oid string) *Entry {
	if t, ok := libTitle(oid); ok {
		parent := map[string]string{"ML": "0", "MLv": "ML", "MLp": "ML", "MLpA": "MLp"}[oid]
		if parent == "" {
			parent = "MLv"
		}
		return container(oid, parent, t, len(l.libChildren(oid)))
	}
	p, parts, _ := splitID(oid)
	g := l.libraryGroups()
	if p == "MS" && len(parts) > 0 && g.series[parts[0]] != nil {
		sh := g.series[parts[0]]
		if len(parts) == 1 {
			return container(oid, "MLvS", sh.name, len(sh.seasons))
		}
		return container(oid, makeID("MS", parts[0]), "Season "+parts[1], len(l.libChildren(oid)))
	}
	if p == "MP" && len(parts) > 0 {
		if len(parts) == 1 {
			return container(oid, "MLp", parts[0], len(l.libChildren(oid)))
		}
		m, err := strconv.Atoi(parts[1])
		if err != nil || m < 1 || m > 12 {
			return nil
		}
		return containerC(oid, makeID("MP", parts[0]), MONTHS[m-1]+" "+parts[0], len(l.libChildren(oid)),
			"object.container.album.photoAlbum")
	}
	return nil
}

// ---- Music by artist / album / genre (from metadata) ----

type musicView struct{ cid, title, g, cls string }

var MUSIC_VIEWS = []musicView{{"MUa", "Artists", "a", "object.container.person.musicArtist"},
	{"MUl", "Albums", "l", "object.container.album.musicAlbum"},
	{"MUg", "Genres", "g", "object.container.genre.musicGenre"}, {"MUt", "All tracks", "", ""}}

func (l *Library) Music() *music {
	var ver int64
	if l.Meta != nil {
		ver = l.Meta.version.Load()
	}
	l.mu.Lock()
	if l.musicV != nil && l.musicVer == ver {
		m := l.musicV
		l.mu.Unlock()
		return m
	}
	l.mu.Unlock()
	m := &music{a: map[string][]audioTrack{}, l: map[string][]audioTrack{}, g: map[string][]audioTrack{}}
	if l.Meta != nil {
		for _, t := range l.Meta.AudioIndex() {
			m.all = append(m.all, t)
			k := firstNonEmpty(t.meta.S("artist"), "Unknown artist")
			m.a[k] = append(m.a[k], t)
			k = firstNonEmpty(t.meta.S("album"), "Unknown album")
			m.l[k] = append(m.l[k], t)
			k = firstNonEmpty(t.meta.S("genre"), "No genre")
			m.g[k] = append(m.g[k], t)
		}
	}
	less := func(a, b audioTrack) bool {
		for _, k := range []string{"artist", "album"} {
			if a.meta.S(k) != b.meta.S(k) {
				return naturalLess(a.meta.S(k), b.meta.S(k))
			}
		}
		if a.meta.I("track") != b.meta.I("track") {
			return a.meta.I("track") < b.meta.I("track")
		}
		return naturalLess(firstNonEmpty(a.meta.S("title"), filepath.Base(a.path)), firstNonEmpty(b.meta.S("title"), filepath.Base(b.path)))
	}
	for _, grp := range []map[string][]audioTrack{m.a, m.l, m.g} {
		for _, v := range grp {
			sort.SliceStable(v, func(i, j int) bool { return less(v[i], v[j]) })
		}
	}
	sort.SliceStable(m.all, func(i, j int) bool { return less(m.all[i], m.all[j]) })
	l.mu.Lock()
	l.musicVer, l.musicV = ver, m
	l.mu.Unlock()
	return m
}

func (m *music) group(g string) map[string][]audioTrack {
	switch g {
	case "a":
		return m.a
	case "l":
		return m.l
	case "g":
		return m.g
	}
	return nil
}

func (l *Library) musicItems(parent string, tracks []audioTrack) []*Entry {
	var out []*Entry
	for _, t := range tracks {
		if key, rel, ok := l.Locate(t.path); ok {
			if e := l.Item(makeID("Z", parent, key, rel), parent, t.path, "", -1, 0, "", nil); e != nil {
				out = append(out, e)
			}
		}
	}
	return out
}

func sortedNames(m map[string][]audioTrack) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.SliceStable(keys, func(i, j int) bool { return naturalLess(keys[i], keys[j]) })
	return keys
}

func (l *Library) musicChildren(oid string) []*Entry {
	m := l.Music()
	if oid == "MU" {
		var out []*Entry
		for _, v := range MUSIC_VIEWS {
			n := len(m.all)
			if v.g != "" {
				n = len(m.group(v.g))
			}
			out = append(out, container(v.cid, "MU", v.title, n))
		}
		return out
	}
	for _, v := range MUSIC_VIEWS {
		if oid == v.cid {
			if v.g == "" {
				return l.musicItems(v.cid, m.all)
			}
			var out []*Entry
			grp := m.group(v.g)
			for _, name := range sortedNames(grp) {
				out = append(out, containerC(makeID("MV", v.g, name), v.cid, name, len(grp[name]), v.cls))
			}
			return out
		}
	}
	p, parts, _ := splitID(oid)
	if p == "MV" && len(parts) == 2 && m.group(parts[0]) != nil {
		return l.musicItems(oid, m.group(parts[0])[parts[1]])
	}
	return nil
}

func (l *Library) musicGet(oid string) *Entry {
	if oid == "MU" {
		parent := "0"
		if l.cfg.Bool("show_media_library") {
			parent = "ML"
		}
		return container("MU", parent, "Music", 4)
	}
	for _, v := range MUSIC_VIEWS {
		if oid == v.cid {
			return container(v.cid, "MU", v.title, len(l.musicChildren(v.cid)))
		}
	}
	p, parts, _ := splitID(oid)
	if p == "MV" && len(parts) == 2 && l.Music().group(parts[0]) != nil {
		for _, v := range MUSIC_VIEWS {
			if v.g == parts[0] {
				return containerC(oid, v.cid, parts[1], len(l.Music().group(parts[0])[parts[1]]), v.cls)
			}
		}
	}
	if p == "Z" && len(parts) == 3 {
		path := l.AbsPath(parts[1], parts[2])
		if path != "" && isFile(path) {
			if strings.HasPrefix(parts[0], "ML") || strings.HasPrefix(parts[0], "MS") || strings.HasPrefix(parts[0], "MP") {
				return l.libItem(parts[0], path, nil)
			}
			return l.Item(oid, parts[0], path, "", -1, 0, "", nil)
		}
	}
	return nil
}

func hasPlayable(sc *Scan) bool {
	for _, m := range sc.Media {
		if m.Kind != "image" {
			return true
		}
	}
	return false
}

func (l *Library) count(sc *Scan) int {
	if sc == nil {
		return 0
	}
	n := len(sc.Dirs) + len(sc.Media) + len(sc.Lists)
	if l.cfg.Bool("show_transcode_folder") && hasPlayable(sc) {
		n++
	}
	return n
}

func joinRel(rel, n string) string {
	if rel == "" {
		return n
	}
	return filepath.Join(rel, n)
}

func (l *Library) dirChildren(key, rel, oid string) []*Entry {
	d := l.AbsPath(key, rel)
	if d == "" {
		return nil
	}
	sc := l.Scan(d)
	if sc == nil {
		return nil
	}
	var out []*Entry
	if l.cfg.Bool("show_transcode_folder") && hasPlayable(sc) {
		out = append(out, container(makeID("T", key, rel), oid, "#--TRANSCODE--#", l.transcodeCount(sc)))
	}
	for _, n := range sc.Dirs {
		sub := l.Scan(filepath.Join(d, n))
		c := container(makeID("S", key, joinRel(rel, n)), oid, n, l.count(sub))
		c.Cover = scanCover(sub)
		out = append(out, c)
	}
	for _, n := range sc.Lists {
		out = append(out, containerC(makeID("L", key, joinRel(rel, n)), oid, l.TitleFor(n),
			len(readM3U(filepath.Join(d, n))), "object.container.playlistContainer"))
	}
	for _, m := range sc.Media {
		if e := l.Item(makeID("S", key, joinRel(rel, m.Name)), oid, filepath.Join(d, m.Name), "", m.Size, m.Mtime, "", sc); e != nil {
			out = append(out, e)
		}
	}
	return out
}

type variant struct{ id, suffix string }

var chNames = map[int]string{1: "Mono", 2: "Stereo", 6: "5.1", 8: "7.1"}

func (l *Library) variants(path, kind string, sc *Scan) []variant {
	v := []variant{{"none", ""}}
	if kind != "video" {
		return v
	}
	for _, s := range l.Sidecars(path, sc) {
		name := filepath.Base(s)
		if lang := subFileLang(s); lang != "" {
			name = langName(lang)
		}
		v = append(v, variant{"sub:" + filepath.Base(s), " [Sub: " + name + "]"})
	}
	meta := Meta{}
	if l.Meta != nil {
		meta = l.Meta.Get(path, -1, 0, false)
	}
	if meta.I("schema") >= 2 { // real tracks with languages known
		at := meta.Tracks("atracks")
		if len(at) > 1 {
			for _, a := range at {
				chn := asInt(a["ch"])
				ch := chNames[chn]
				if ch == "" && chn > 0 {
					ch = strconv.Itoa(chn) + "ch"
				}
				i := asInt(a["i"])
				v = append(v, variant{sprintf("atrack:%d", i), sprintf(" [Audio %d: %s %s %s]", i+1,
					langName(asStr(a["lang"])), strings.ToUpper(asStr(a["codec"])), ch)})
			}
		}
		for _, t := range meta.Tracks("stracks") {
			i := asInt(t["i"])
			f := ""
			if asBool(t["forced"]) {
				f = " forced"
			}
			v = append(v, variant{sprintf("esub:%d", i), sprintf(" [Sub %d: %s%s]", i+1, langName(asStr(t["lang"])), f)})
		}
		return v
	}
	if contains([]string{"mkv", "m2ts", "ts", "mts", "mp4", "avi"}, extOf(path)) {
		v = append(v, variant{"esub:0", " [Embedded sub 1]"}, variant{"esub:1", " [Embedded sub 2]"},
			variant{"atrack:1", " [Audio track 2]"})
	}
	return v
}

func (l *Library) transcodeCount(sc *Scan) int {
	n := 0
	for _, m := range sc.Media {
		switch m.Kind {
		case "audio":
			n++
		case "video":
			n += len(l.variants(filepath.Join(sc.Path, m.Name), m.Kind, sc))
		}
	}
	return n
}

func (l *Library) transcodeChildren(key, rel, oid string) []*Entry {
	d := l.AbsPath(key, rel)
	if d == "" {
		return nil
	}
	sc := l.Scan(d)
	if sc == nil {
		return nil
	}
	var out []*Entry
	for _, m := range sc.Media {
		if m.Kind == "image" {
			continue
		}
		path := filepath.Join(d, m.Name)
		for _, v := range l.variants(path, m.Kind, sc) {
			if e := l.Item(makeID("X", key, joinRel(rel, m.Name), v.id), oid, path, l.TitleFor(m.Name)+v.suffix,
				m.Size, m.Mtime, v.id, sc); e != nil {
				out = append(out, e)
			}
		}
	}
	return out
}

func (l *Library) Children(oid string) []*Entry {
	out := l.children(oid)
	if strings.HasPrefix(oid, "T:") {
		return out
	}
	return l.withResume(out)
}

func isLibID(oid string) bool {
	return strings.HasPrefix(oid, "ML") || strings.HasPrefix(oid, "MS:") || strings.HasPrefix(oid, "MP:")
}

func (l *Library) children(oid string) []*Entry {
	switch oid {
	case "0":
		return l.rootChildren()
	case "R":
		var out []*Entry
		for _, kr := range l.Recent() {
			if p := l.AbsPath(kr[0], kr[1]); p != "" && isFile(p) {
				if e := l.Item(makeID("Y", kr[0], kr[1]), "R", p, "", -1, 0, "", nil); e != nil {
					out = append(out, e)
				}
			}
		}
		return out
	case "P":
		return l.playlistEntries("P", PLAYLIST_FILE, []string{"P"})
	case "W":
		var out []*Entry
		for i, s := range l.cfg.List("web_streams") {
			m, _ := s.(map[string]any)
			out = append(out, streamItem("U:"+strconv.Itoa(i), "W", firstNonEmpty(asStr(m["title"]), asStr(m["url"])), asStr(m["url"])))
		}
		return out
	}
	if isLibID(oid) {
		return l.libChildren(oid)
	}
	if strings.HasPrefix(oid, "MU") || strings.HasPrefix(oid, "MV:") {
		return l.musicChildren(oid)
	}
	p, parts, _ := splitID(oid)
	if len(parts) == 0 {
		return nil
	}
	switch {
	case p == "S" && len(parts) == 2:
		return l.dirChildren(parts[0], parts[1], oid)
	case p == "T" && len(parts) == 2:
		return l.transcodeChildren(parts[0], parts[1], oid)
	case p == "L" && len(parts) == 2:
		if path := l.AbsPath(parts[0], parts[1]); path != "" {
			return l.playlistEntries(oid, path, append([]string{"L"}, parts...))
		}
	}
	return nil
}

func (l *Library) Get(oid string) *Entry {
	switch oid {
	case "0":
		return container("0", "-1", l.cfg.Str("name"), len(l.rootChildren()))
	case "R", "P", "W":
		for _, c := range l.rootChildren() {
			if c.ID == oid {
				return c
			}
		}
		return nil
	}
	if isLibID(oid) {
		return l.libGet(oid)
	}
	if strings.HasPrefix(oid, "MU") || strings.HasPrefix(oid, "MV:") || strings.HasPrefix(oid, "Z:") {
		return l.musicGet(oid)
	}
	p, parts, ok := splitID(oid)
	if !ok {
		return nil
	}
	if p == "RS" && len(parts) == 4 {
		path := l.AbsPath(parts[0], parts[1])
		if path == "" || !isFile(path) {
			return nil
		}
		e := l.Item(makeID("S", parts[0], parts[1]), parts[3], path, "", -1, 0, "", nil)
		if e == nil {
			return nil
		}
		r := *e
		r.ID, r.Variant, r.Deletable = oid, "resume:"+parts[2], false
		sec, _ := strconv.Atoi(parts[2])
		r.Title = resumeTitle(sec, e.Title)
		return &r
	}
	if p == "U" {
		i, err := strconv.Atoi(strings.SplitN(oid, ":", 2)[1])
		ws := l.cfg.List("web_streams")
		if err != nil || i < 0 || i >= len(ws) {
			return nil
		}
		m, _ := ws[i].(map[string]any)
		return streamItem(oid, "W", firstNonEmpty(asStr(m["title"]), asStr(m["url"])), asStr(m["url"]))
	}
	if contains([]string{"S", "T", "X", "Y", "L"}, p) && len(parts) >= 2 {
		key, rel := parts[0], parts[1]
		path := l.AbsPath(key, rel)
		if path == "" || !exists(path) {
			return nil
		}
		parentRel := filepath.Dir(rel)
		if parentRel == "." {
			parentRel = ""
		}
		switch {
		case p == "S" && isDir(path):
			parent, title := makeID("S", key, parentRel), filepath.Base(path)
			if rel == "" {
				parent = "0"
				if s := l.Share(key); s != nil {
					title = s.Name
				}
			}
			sc := l.Scan(path)
			c := container(oid, parent, title, l.count(sc))
			c.Cover = scanCover(sc)
			return c
		case p == "T":
			sc := l.Scan(path)
			if sc == nil {
				sc = &Scan{}
			}
			return container(oid, makeID("S", key, rel), "#--TRANSCODE--#", l.transcodeCount(sc))
		case p == "L":
			return containerC(oid, makeID("S", key, parentRel), l.TitleFor(filepath.Base(path)), len(readM3U(path)),
				"object.container.playlistContainer")
		}
		if mediaKind(path) == "" {
			return nil
		}
		switch {
		case p == "S":
			return l.Item(oid, makeID("S", key, parentRel), path, "", -1, 0, "", nil)
		case p == "Y":
			return l.Item(oid, "R", path, "", -1, 0, "", nil)
		case p == "X" && len(parts) == 3:
			// the variant comes from the client: accept only ones we offer ("sub:../x.srt" escapes the share)
			suffix, known := "", false
			for _, v := range l.variants(path, mediaKind(path), nil) {
				if v.id == parts[2] {
					suffix, known = v.suffix, true
				}
			}
			if !known {
				return nil
			}
			return l.Item(oid, makeID("T", key, parentRel), path, l.TitleFor(filepath.Base(path))+suffix, -1, 0, parts[2], nil)
		}
	}
	if p == "M" && len(parts) > 0 {
		if m3u, parent := l.playlistPath(parts); m3u != "" {
			for _, e := range l.playlistEntries(parent, m3u, parts[:len(parts)-1]) {
				if e.ID == oid {
					return e
				}
			}
		}
	}
	return nil
}

// ---- Search ----

var (
	searchWordRe  = regexp.MustCompile(`(?:dc:title|upnp:artist|upnp:album|upnp:genre)\s+contains\s+"([^"]*)"`)
	searchClassRe = regexp.MustCompile(`upnp:class\s+(?:derivedfrom|=)\s+"([^"]*)"`)
)

func (l *Library) Search(criteria string, limit int) []*Entry {
	var words []string
	for _, m := range searchWordRe.FindAllStringSubmatch(criteria, -1) {
		words = append(words, strings.ToLower(m[1]))
	}
	want := map[string]bool{}
	for _, m := range searchClassRe.FindAllStringSubmatch(criteria, -1) {
		for k, v := range UPNP_CLASS {
			if strings.HasPrefix(v, m[1]) || strings.HasPrefix(m[1], v) {
				want[k] = true
			}
		}
	}
	var out []*Entry
	for _, s := range l.Shares() {
		done := false
		walkDirs(s.Path, false, func(dir string, ents []os.DirEntry) bool {
			if done {
				return false
			}
			var files []string
			for _, e := range ents {
				if !e.IsDir() {
					files = append(files, e.Name())
				}
			}
			sort.SliceStable(files, func(i, j int) bool { return naturalLess(files[i], files[j]) })
			for _, f := range files {
				k := mediaKind(f)
				if k == "" || (len(want) > 0 && !want[k]) {
					continue
				}
				lf, all := strings.ToLower(f), true
				for _, w := range words {
					all = all && strings.Contains(lf, w)
				}
				if !all {
					continue
				}
				p := filepath.Join(dir, f)
				rel, _ := filepath.Rel(s.Path, p)
				prel := filepath.Dir(rel)
				if prel == "." {
					prel = ""
				}
				if e := l.Item(makeID("S", s.Key, rel), makeID("S", s.Key, prel), p, "", -1, 0, "", nil); e != nil {
					out = append(out, e)
					if len(out) >= limit {
						done = true
						return false
					}
				}
			}
			return true
		})
		if done {
			break
		}
	}
	return out
}
