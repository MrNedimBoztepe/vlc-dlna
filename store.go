package main

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// writeJSON writes atomically (temp file + rename).
func writeJSON(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	os.MkdirAll(filepath.Dir(path), 0o755)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func readJSON(path string, v any) {
	if b, err := os.ReadFile(path); err == nil {
		json.Unmarshal(b, v)
	}
}

func mtimeOf(st os.FileInfo) float64 { return float64(st.ModTime().UnixNano()) / 1e9 }

// --------------------------------------------------------------------------- //
// Metadata cache (JSON file + memory) with a background indexer
// --------------------------------------------------------------------------- //

const META_SCHEMA = 2 // 2 = with audio/subtitle tracks and languages

type metaEntry struct {
	Mtime float64 `json:"mtime"`
	Size  int64   `json:"size"`
	Data  Meta    `json:"data"`
}

type MetaStore struct {
	cfg        *Config
	lib        *Library
	file       string
	mu         sync.RWMutex
	mem        map[string]metaEntry
	qmu        sync.Mutex
	qcond      *sync.Cond
	queue      []string
	queued     map[string]bool
	version    atomic.Int64
	done       atomic.Int64
	failed     atomic.Int64
	lastSource sync.Map
	dirty      atomic.Bool
}

func NewMetaStore(cfg *Config, lib *Library) *MetaStore {
	m := &MetaStore{cfg: cfg, lib: lib, file: filepath.Join(CACHE_DIR, "meta.json"),
		mem: map[string]metaEntry{}, queued: map[string]bool{}}
	m.qcond = sync.NewCond(&m.qmu)
	readJSON(m.file, &m.mem)
	go m.worker()
	go func() { // write at most every 10 s
		for range time.Tick(10 * time.Second) {
			m.flush()
		}
	}()
	return m
}

func (m *MetaStore) flush() {
	if m.dirty.Swap(false) {
		m.mu.RLock()
		b, _ := json.Marshal(m.mem)
		m.mu.RUnlock()
		tmp := m.file + ".tmp"
		if os.WriteFile(tmp, b, 0o644) == nil {
			os.Rename(tmp, m.file)
		}
	}
}

func (m *MetaStore) Tools() map[string]string {
	t := map[string]string{"ffprobe": findTool(m.cfg, "ffprobe_path", "ffprobe"),
		"mediainfo": findTool(m.cfg, "mediainfo_path", "mediainfo"), "builtin": "built-in"}
	if runtime.GOOS == "darwin" {
		t["spotlight"] = "/usr/bin/mdls"
	}
	return t
}

func (m *MetaStore) Enabled() bool { return m.cfg.Str("metadata_source") != "off" }

func fresh(e metaEntry, size int64, mtime float64) bool {
	return e.Size == size && math.Abs(e.Mtime-mtime) < 1
}

// Get returns cached data; size<0 skips the freshness check.
func (m *MetaStore) Get(path string, size int64, mtime float64, request bool) Meta {
	if !m.Enabled() {
		return Meta{}
	}
	m.mu.RLock()
	e, ok := m.mem[path]
	m.mu.RUnlock()
	if ok && (size < 0 || fresh(e, size, mtime)) {
		if e.Data == nil {
			return Meta{}
		}
		return e.Data
	}
	if request {
		m.Request(path, true)
	}
	return Meta{}
}

func (m *MetaStore) Request(path string, front bool) {
	m.qmu.Lock()
	defer m.qmu.Unlock()
	if m.queued[path] {
		return
	}
	m.queued[path] = true
	if front {
		m.queue = append([]string{path}, m.queue...)
	} else {
		m.queue = append(m.queue, path)
	}
	m.qcond.Signal()
}

func (m *MetaStore) Drop(path string) {
	m.mu.Lock()
	delete(m.mem, path)
	m.mu.Unlock()
	m.dirty.Store(true)
	m.version.Add(1)
}

func (m *MetaStore) Pending() int { m.qmu.Lock(); defer m.qmu.Unlock(); return len(m.queue) }

func (m *MetaStore) Rescan(force bool) {
	if force {
		m.mu.Lock()
		m.mem = map[string]metaEntry{}
		m.mu.Unlock()
		m.dirty.Store(true)
		m.version.Add(1)
	}
	go m.walk()
}

func (m *MetaStore) schemaOf(d Meta) int {
	if v := d.I("schema"); v > 0 {
		return v
	}
	return 1
}

func (m *MetaStore) walk() {
	// re-read older entries without track info once ffprobe is available
	src := m.cfg.Str("metadata_source")
	upgrade := m.Tools()["ffprobe"] != "" && (src == "auto" || src == "ffprobe")
	for _, s := range m.lib.Shares() {
		walkMedia(s.Path, false, func(p string, st os.FileInfo) {
			k := mediaKind(p)
			if k != "video" && k != "audio" {
				return
			}
			m.mu.RLock()
			e, ok := m.mem[p]
			m.mu.RUnlock()
			if !ok || !fresh(e, st.Size(), mtimeOf(st)) {
				m.Request(p, false)
			} else if upgrade && k == "video" && m.schemaOf(e.Data) < META_SCHEMA {
				m.Request(p, false)
			}
		})
	}
}

func (m *MetaStore) Extract(path string) Meta {
	src := m.cfg.Str("metadata_source")
	order := []string{src}
	if src == "auto" {
		order = []string{"ffprobe", "mediainfo", "spotlight", "builtin"}
	}
	tools := m.Tools()
	for _, name := range order {
		exe := tools[name]
		if exe == "" {
			continue
		}
		var r Meta
		switch name {
		case "ffprobe":
			r = metaFFprobe(path, exe)
		case "mediainfo":
			r = metaMediainfo(path, exe)
		case "spotlight":
			r = metaSpotlight(path)
		default:
			r = metaInternal(path)
		}
		if len(r) > 0 {
			r["source"], r["schema"] = name, float64(META_SCHEMA)
			return r
		}
	}
	return Meta{}
}

func (m *MetaStore) worker() {
	for {
		m.qmu.Lock()
		for len(m.queue) == 0 {
			m.qcond.Wait()
		}
		path := m.queue[0]
		m.queue = m.queue[1:]
		delete(m.queued, path)
		m.qmu.Unlock()
		if !m.Enabled() {
			continue
		}
		st, err := os.Stat(path)
		if err != nil {
			continue
		}
		m.mu.RLock()
		e, ok := m.mem[path]
		m.mu.RUnlock()
		if ok && fresh(e, st.Size(), mtimeOf(st)) && (m.schemaOf(e.Data) >= META_SCHEMA ||
			mediaKind(path) != "video" || m.Tools()["ffprobe"] == "") {
			continue
		}
		data := m.Extract(path)
		if len(data) > 0 {
			m.done.Add(1)
			src := data.S("source")
			v, _ := m.lastSource.LoadOrStore(src, new(atomic.Int64))
			v.(*atomic.Int64).Add(1)
		} else {
			m.failed.Add(1)
		}
		m.mu.Lock()
		m.mem[path] = metaEntry{mtimeOf(st), st.Size(), data}
		m.mu.Unlock()
		m.dirty.Store(true)
		m.version.Add(1)
	}
}

type audioTrack struct {
	path string
	meta Meta
}

// AudioIndex lists all music tracks with tags (for the music view).
func (m *MetaStore) AudioIndex() []audioTrack {
	m.mu.RLock()
	var out []audioTrack
	for p, e := range m.mem {
		if len(e.Data) > 0 && mediaKind(p) == "audio" {
			out = append(out, audioTrack{p, e.Data})
		}
	}
	m.mu.RUnlock()
	keep := out[:0]
	for _, t := range out {
		if _, _, ok := m.lib.Locate(t.path); ok && exists(t.path) {
			keep = append(keep, t)
		}
	}
	return keep
}

func (m *MetaStore) Count() int { m.mu.RLock(); defer m.mu.RUnlock(); return len(m.mem) }

// --------------------------------------------------------------------------- //
// Watch status: progress per file, "watched" from a threshold (default 85 %)
// --------------------------------------------------------------------------- //

type Watch struct {
	Progress float64 `json:"progress"`
	Played   bool    `json:"played"`
	Count    int     `json:"count"`
	Last     float64 `json:"last"`
}

type WatchStore struct {
	cfg     *Config
	file    string
	mu      sync.Mutex
	mem     map[string]Watch
	version atomic.Int64
}

func NewWatchStore(cfg *Config) *WatchStore {
	w := &WatchStore{cfg: cfg, file: filepath.Join(CACHE_DIR, "watch.json"), mem: map[string]Watch{}}
	readJSON(w.file, &w.mem)
	return w
}

func (w *WatchStore) Get(path string) (Watch, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	v, ok := w.mem[path]
	return v, ok
}

// State is "new", "started" or "watched".
func (w *WatchStore) State(path string) string {
	v, ok := w.Get(path)
	switch {
	case !ok:
		return "new"
	case v.Played:
		return "watched"
	case v.Progress >= 0.02:
		return "started"
	}
	return "new"
}

func (w *WatchStore) saveLocked() {
	writeJSON(w.file, w.mem)
	w.version.Add(1)
}

func (w *WatchStore) Record(path string, fraction float64) {
	fraction = math.Max(0, math.Min(1, fraction))
	w.mu.Lock()
	defer w.mu.Unlock()
	v := w.mem[path]
	if fraction >= float64(w.cfg.Int("watched_threshold"))/100 {
		if !v.Played || v.Progress < 0.98 {
			v.Count++
		}
		v.Played, v.Progress = true, 1
	} else {
		v.Progress = fraction
	}
	v.Last = float64(time.Now().UnixNano()) / 1e9
	w.mem[path] = v
	w.saveLocked()
}

func (w *WatchStore) Set(path string, played bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if played {
		v := w.mem[path]
		w.mem[path] = Watch{Progress: 1, Played: true, Count: max(1, v.Count), Last: float64(time.Now().UnixNano()) / 1e9}
	} else {
		delete(w.mem, path)
	}
	w.saveLocked()
}

func (w *WatchStore) Drop(path string) { w.Set(path, false) }

// --------------------------------------------------------------------------- //
// Formatting helpers
// --------------------------------------------------------------------------- //

// metaSummary, e.g. "1:42:10 · 1920x1080 · h264/ac3"
func metaSummary(m Meta) string {
	if len(m) == 0 {
		return ""
	}
	var bits []string
	if d := m.F("duration"); d > 0 {
		bits = append(bits, fmtClock(int(d)))
	}
	if m.I("width") > 0 && m.I("height") > 0 {
		bits = append(bits, itoa(m.I("width"))+"x"+itoa(m.I("height")))
	}
	var cs []string
	for _, c := range []string{m.S("vcodec"), m.S("acodec")} {
		if c != "" {
			cs = append(cs, c)
		}
	}
	if len(cs) > 0 {
		bits = append(bits, strings.Join(cs, "/"))
	}
	if a := m.S("artist"); a != "" {
		if al := m.S("album"); al != "" {
			a += " – " + al
		}
		bits = append(bits, a)
	}
	return strings.Join(bits, " · ")
}

func fmtClock(sec int) string {
	if sec >= 3600 {
		return sprintf("%d:%02d:%02d", sec/3600, sec%3600/60, sec%60)
	}
	return sprintf("%d:%02d", sec/60, sec%60)
}

func fmtDuration(sec float64) string {
	sec = math.Max(0, sec)
	h := math.Floor(sec / 3600)
	rem := sec - h*3600
	mi := math.Floor(rem / 60)
	return sprintf("%d:%02d:%06.3f", int(h), int(mi), rem-mi*60)
}
