package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Meta holds probed media info. Values are float64, string, bool or []Track, as in JSON.
type Meta map[string]any

func (m Meta) S(k string) string {
	if m == nil {
		return ""
	}
	s, _ := m[k].(string)
	return s
}

func (m Meta) F(k string) float64 {
	if m == nil {
		return 0
	}
	switch v := m[k].(type) {
	case float64:
		return v
	case int:
		return float64(v)
	}
	return 0
}

func (m Meta) I(k string) int { return int(m.F(k)) }

func (m Meta) Tracks(k string) []map[string]any {
	if m == nil {
		return nil
	}
	switch v := m[k].(type) {
	case []map[string]any:
		return v
	case []any:
		out := make([]map[string]any, 0, len(v))
		for _, x := range v {
			if t, ok := x.(map[string]any); ok {
				out = append(out, t)
			}
		}
		return out
	}
	return nil
}

// --------------------------------------------------------------------------- //
// Active streams
// --------------------------------------------------------------------------- //

type Stream struct {
	ID, Path, Client, Mode, Title, Renderer string
	Started                                 time.Time
	Bytes                                   atomic.Int64
	cancel                                  chan struct{}
	abort                                   func() // ends a write that blocks because the device is paused or slow
	once                                    sync.Once
	proc                                    *exec.Cmd
	mu                                      sync.Mutex
}

func (s *Stream) Cancelled() bool {
	select {
	case <-s.cancel:
		return true
	default:
		return false
	}
}

func (s *Stream) SetProc(c *exec.Cmd) { s.mu.Lock(); s.proc = c; s.mu.Unlock() }

func (s *Stream) stop() {
	s.once.Do(func() {
		close(s.cancel)
		if s.abort != nil {
			s.abort()
		}
	})
	s.mu.Lock()
	if s.proc != nil && s.proc.Process != nil && s.proc.ProcessState == nil {
		s.proc.Process.Kill()
	}
	s.mu.Unlock()
}

type Streams struct {
	mu     sync.Mutex
	active map[string]*Stream
}

func NewStreams() *Streams { return &Streams{active: map[string]*Stream{}} }

func randHex(n int) string { b := make([]byte, n); rand.Read(b); return hex.EncodeToString(b) }

func (ss *Streams) Add(s *Stream) *Stream {
	s.ID, s.Started, s.cancel = randHex(4), time.Now(), make(chan struct{})
	ss.mu.Lock()
	ss.active[s.ID] = s
	ss.mu.Unlock()
	return s
}

func (ss *Streams) Remove(id string) { ss.mu.Lock(); delete(ss.active, id); ss.mu.Unlock() }

func (ss *Streams) Stop(id string) bool {
	ss.mu.Lock()
	s := ss.active[id]
	ss.mu.Unlock()
	if s != nil {
		s.stop()
	}
	return s != nil
}

func (ss *Streams) hits(f func(*Stream) bool) []*Stream {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	var out []*Stream
	for _, s := range ss.active {
		if f(s) {
			out = append(out, s)
		}
	}
	return out
}

func (ss *Streams) StopPath(path string) int {
	h := ss.hits(func(s *Stream) bool { return s.Path == path })
	for _, s := range h {
		s.stop()
	}
	return len(h)
}

func (ss *Streams) StopTranscodesFor(client string) {
	for _, s := range ss.hits(func(s *Stream) bool { return s.Client == client && s.Mode == "transcoded" }) {
		s.stop()
	}
}

func (ss *Streams) Snapshot() []map[string]any {
	out := []map[string]any{}
	for _, s := range ss.hits(func(*Stream) bool { return true }) {
		out = append(out, map[string]any{"id": s.ID, "path": s.Path, "client": s.Client, "mode": s.Mode,
			"title": s.Title, "renderer": s.Renderer, "started": float64(s.Started.UnixNano()) / 1e9,
			"bytes": s.Bytes.Load()})
	}
	return out
}

// --------------------------------------------------------------------------- //
// Thumbnails
// --------------------------------------------------------------------------- //

type Thumbs struct {
	cfg   *Config
	dir   string
	sem   chan struct{}
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

func NewThumbs(cfg *Config) *Thumbs {
	d := filepath.Join(CACHE_DIR, "thumbs")
	os.MkdirAll(d, 0o755)
	n := cfg.Int("thumbnail_workers")
	if n < 1 {
		n = 1
	}
	return &Thumbs{cfg: cfg, dir: d, sem: make(chan struct{}, n), locks: map[string]*sync.Mutex{}}
}

func (t *Thumbs) key(path string) string {
	st, err := os.Stat(path)
	if err != nil {
		return ""
	}
	h := sha1.Sum([]byte(fmt.Sprintf("%s|%d|%d", path, st.ModTime().UnixNano(), st.Size())))
	return hex.EncodeToString(h[:])
}

func (t *Thumbs) Drop(path string) {
	if k := t.key(path); k != "" {
		os.Remove(filepath.Join(t.dir, k+".jpg"))
		os.Remove(filepath.Join(t.dir, k+".fail"))
	}
}

func (t *Thumbs) Get(path, kind string) string {
	if kind == "image" && contains([]string{"jpg", "jpeg", "png"}, extOf(path)) {
		if st, err := os.Stat(path); err == nil && st.Size() < 1_500_000 {
			return path
		}
	}
	k := t.key(path)
	if k == "" {
		return ""
	}
	out, fail := filepath.Join(t.dir, k+".jpg"), filepath.Join(t.dir, k+".fail")
	if exists(out) {
		return out
	}
	if exists(fail) {
		return ""
	}
	t.mu.Lock()
	lk := t.locks[k]
	if lk == nil {
		lk = &sync.Mutex{}
		t.locks[k] = lk
	}
	t.mu.Unlock()
	lk.Lock()
	ok := exists(out)
	if !ok {
		t.sem <- struct{}{}
		ok = t.generate(path, out, kind)
		<-t.sem
	}
	lk.Unlock()
	t.mu.Lock()
	delete(t.locks, k)
	t.mu.Unlock()
	if !ok {
		os.WriteFile(fail, nil, 0o644)
		return ""
	}
	return out
}

func (t *Thumbs) seeks(kind string) []int {
	if kind == "image" {
		return []int{0}
	}
	return []int{t.cfg.Int("thumbnail_seek"), 3, 0}
}

func (t *Thumbs) generate(path, out, kind string) bool {
	if ff := findTool(t.cfg, "ffmpeg_path", "ffmpeg"); ff != "" { // much faster than VLC's scene filter
		for _, seek := range t.seeks(kind) {
			args := []string{ff, "-hide_banner", "-loglevel", "error", "-nostdin", "-y"}
			if seek > 0 {
				args = append(args, "-ss", strconv.Itoa(seek))
			}
			args = append(args, "-i", path, "-frames:v", "1", "-vf", "scale=320:-2", "-q:v", "4", out)
			runTimeout(20*time.Second, args...)
			if st, err := os.Stat(out); err == nil && st.Size() > 0 {
				return true
			}
		}
	}
	vlc := findVLC(t.cfg)
	if vlc == "" {
		return false
	}
	for _, seek := range t.seeks(kind) {
		tmp, err := os.MkdirTemp(t.dir, "th")
		if err != nil {
			return false
		}
		args := append(vlcBaseArgs(vlc), "--no-audio", "--vout=dummy", "--video-filter=scene",
			"--scene-format=jpg", "--scene-ratio=1", "--scene-replace", "--scene-prefix=thumb",
			"--scene-path="+tmp, "--scene-width=320", fmt.Sprintf("--start-time=%d", seek),
			fmt.Sprintf("--stop-time=%d", seek+1), "--image-duration=1", path, "vlc://quit")
		runTimeout(25*time.Second, args...)
		ents, _ := os.ReadDir(tmp)
		for _, e := range ents {
			n := strings.ToLower(e.Name())
			if strings.HasSuffix(n, ".jpg") || strings.HasSuffix(n, ".jpeg") || strings.HasSuffix(n, ".png") {
				if st, err := os.Stat(filepath.Join(tmp, e.Name())); err == nil && st.Size() > 0 {
					os.Rename(filepath.Join(tmp, e.Name()), out)
					os.RemoveAll(tmp)
					return true
				}
			}
		}
		os.RemoveAll(tmp)
	}
	return false
}

// --------------------------------------------------------------------------- //
// Metadata (duration, resolution, codecs, music tags)
//   Sources: ffprobe -> mediainfo -> macOS Spotlight (like Finder) -> built-in MKV/MP4 reader
// --------------------------------------------------------------------------- //

var CODEC_ALIASES = map[string]string{
	// Matroska codec IDs
	"v_mpeg4/iso/avc": "h264", "v_mpegh/iso/hevc": "hevc", "v_mpeg2": "mpeg2video", "v_mpeg1": "mpeg1video",
	"v_mpeg4/iso/asp": "mpeg4", "v_mpeg4/iso/sp": "mpeg4", "v_mpeg4/ms/v3": "msmpeg4v3", "v_vp8": "vp8",
	"v_vp9": "vp9", "v_av1": "av1", "v_ms/vfw/fourcc": "vfw", "v_theora": "theora",
	"a_aac": "aac", "a_ac3": "ac3", "a_eac3": "eac3", "a_dts": "dts", "a_truehd": "truehd", "a_opus": "opus",
	"a_vorbis": "vorbis", "a_flac": "flac", "a_mpeg/l3": "mp3", "a_mpeg/l2": "mp2", "a_pcm/int/lit": "pcm",
	// MP4 FourCCs
	"avc1": "h264", "avc3": "h264", "hvc1": "hevc", "hev1": "hevc", "mp4v": "mpeg4", "av01": "av1",
	"vp09": "vp9", "mp4a": "aac", "ac-3": "ac3", "ec-3": "eac3", "alac": "alac", "opus": "opus", "flac": "flac",
	".mp3": "mp3", "dtsc": "dts", "dtsh": "dts", "dtsl": "dts",
	// Spotlight / mediainfo
	"h.264": "h264", "avc": "h264", "h.265": "hevc", "hevc": "hevc", "mpeg-4 visual": "mpeg4",
	"mpeg video": "mpeg2video", "mpeg-2 video": "mpeg2video", "e-ac-3": "eac3",
	"mpeg audio": "mp3", "mpeg layer 3": "mp3", "mp3": "mp3", "dts": "dts", "apple lossless": "alac",
	"linear pcm": "pcm", "pcm": "pcm", "integer (little endian)": "pcm", "vc-1": "vc1", "wmv3": "vc1",
	"wma": "wmav2", "xvid": "mpeg4", "divx": "mpeg4", "dx50": "mpeg4",
}

func normCodec(c string) string {
	c = strings.ToLower(strings.TrimSpace(c))
	switch {
	case c == "":
		return ""
	case strings.HasPrefix(c, "a_aac"):
		return "aac"
	case strings.HasPrefix(c, "a_dts"):
		return "dts"
	case strings.HasPrefix(c, "a_pcm"):
		return "pcm"
	}
	if v, ok := CODEC_ALIASES[c]; ok {
		return v
	}
	return c
}

// num parses "25/1", "123.4" or numbers; ok=false if missing.
func num(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case string:
		s := strings.TrimSpace(strings.SplitN(x, "/", 2)[0])
		f, err := strconv.ParseFloat(s, 64)
		return f, err == nil
	}
	return 0, false
}

// clean drops empty values (keeps "track"), so the JSON stays small.
func clean(m Meta) Meta {
	for k, v := range m {
		if k == "track" {
			if v == nil {
				delete(m, k)
			}
			continue
		}
		switch x := v.(type) {
		case nil:
			delete(m, k)
		case string:
			if x == "" {
				delete(m, k)
			}
		case float64:
			if x == 0 {
				delete(m, k)
			}
		}
	}
	return m
}

func setNum(m Meta, k string, v any, integer bool) {
	if f, ok := num(v); ok && !math.IsNaN(f) {
		if integer {
			f = math.Trunc(f)
		}
		m[k] = f
	}
}

// ---- Languages ----------------------------------------------------------------

var LANG_CODES = map[string]string{
	"de": "deu", "ger": "deu", "deu": "deu", "en": "eng", "eng": "eng", "fr": "fra", "fre": "fra", "fra": "fra",
	"es": "spa", "spa": "spa", "it": "ita", "ita": "ita", "tr": "tur", "tur": "tur", "nl": "nld", "dut": "nld",
	"nld": "nld", "pl": "pol", "pol": "pol", "ru": "rus", "rus": "rus", "pt": "por", "por": "por", "ja": "jpn",
	"jpn": "jpn", "ko": "kor", "kor": "kor", "zh": "zho", "chi": "zho", "zho": "zho", "ar": "ara", "ara": "ara",
	"sv": "swe", "swe": "swe", "da": "dan", "dan": "dan", "no": "nor", "nor": "nor", "fi": "fin", "fin": "fin",
	"cs": "ces", "cze": "ces", "ces": "ces", "hu": "hun", "hun": "hun", "el": "ell", "gre": "ell", "ell": "ell",
	"hr": "hrv", "hrv": "hrv", "sr": "srp", "srp": "srp", "bs": "bos", "bos": "bos", "ro": "ron", "rum": "ron",
	"ron": "ron", "uk": "ukr", "ukr": "ukr", "he": "heb", "heb": "heb", "hi": "hin", "hin": "hin",
}
var LANG_NAMES = map[string]string{"deu": "German", "eng": "English", "fra": "French", "spa": "Spanish",
	"ita": "Italian", "tur": "Turkish", "nld": "Dutch", "pol": "Polish", "rus": "Russian", "por": "Portuguese",
	"jpn": "Japanese", "kor": "Korean", "zho": "Chinese", "ara": "Arabic", "swe": "Swedish", "dan": "Danish",
	"nor": "Norwegian", "fin": "Finnish", "ces": "Czech", "hun": "Hungarian", "ell": "Greek", "hrv": "Croatian",
	"srp": "Serbian", "bos": "Bosnian", "ron": "Romanian", "ukr": "Ukrainian", "heb": "Hebrew", "hin": "Hindi"}

func normLang(code string) string {
	c := strings.ToLower(strings.TrimSpace(code))
	if c == "" || c == "und" || c == "unk" || c == "mis" || c == "zxx" {
		return ""
	}
	if v, ok := LANG_CODES[c]; ok {
		return v
	}
	return c
}

func langName(code string) string {
	if v, ok := LANG_NAMES[code]; ok {
		return v
	}
	if code == "" {
		return "Unknown"
	}
	return strings.ToUpper(code)
}

var langSplit = regexp.MustCompile(`[,;\s]+`)

// langList: "deu, eng" -> [deu eng]
func langList(v string) []string {
	var out []string
	for _, x := range langSplit.Split(v, -1) {
		if n := normLang(x); n != "" {
			out = append(out, n)
		}
	}
	return out
}

// ---- ffprobe ----------------------------------------------------------------

func runOut(timeout time.Duration, args ...string) ([]byte, error) {
	c := command(args...)
	var buf bytes.Buffer
	c.Stdout = &buf
	if err := c.Start(); err != nil {
		return nil, err
	}
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	select {
	case err := <-done:
		return buf.Bytes(), err
	case <-time.After(timeout):
		c.Process.Kill()
		<-done
		return nil, fmt.Errorf("timeout")
	}
}

func lowerKeys(m map[string]any) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		out[strings.ToLower(k)] = asStr(v)
	}
	return out
}

func metaFFprobe(path, exe string) Meta {
	b, err := runOut(30*time.Second, exe, "-v", "quiet", "-print_format", "json", "-show_format", "-show_streams", path)
	if err != nil {
		return nil
	}
	var d struct {
		Format  map[string]any   `json:"format"`
		Streams []map[string]any `json:"streams"`
	}
	if json.Unmarshal(b, &d) != nil {
		return nil
	}
	ftags, _ := d.Format["tags"].(map[string]any)
	tags := lowerKeys(ftags)
	out := Meta{}
	setNum(out, "duration", d.Format["duration"], false)
	setNum(out, "bitrate", d.Format["bit_rate"], true)
	var atracks, stracks []any
	for _, s := range d.Streams {
		stt, _ := s["tags"].(map[string]any)
		st := lowerKeys(stt)
		disp, _ := s["disposition"].(map[string]any)
		typ := asStr(s["codec_type"])
		switch typ {
		case "audio":
			ch, _ := num(s["channels"])
			atracks = append(atracks, map[string]any{"i": float64(len(atracks)), "lang": normLang(st["language"]),
				"codec": normCodec(asStr(s["codec_name"])), "ch": ch, "title": st["title"],
				"default": asBool(disp["default"])})
		case "subtitle":
			stracks = append(stracks, map[string]any{"i": float64(len(stracks)), "lang": normLang(st["language"]),
				"codec": asStr(s["codec_name"]), "title": st["title"],
				"forced":  asBool(disp["forced"]) || strings.Contains(strings.ToLower(st["title"]), "forced"),
				"default": asBool(disp["default"])})
		}
		if typ == "video" && !asBool(disp["attached_pic"]) {
			if _, ok := out["vcodec"]; !ok {
				out["vcodec"] = normCodec(asStr(s["codec_name"]))
				setNum(out, "width", s["width"], true)
				setNum(out, "height", s["height"], true)
			}
		} else if typ == "audio" {
			if _, ok := out["acodec"]; !ok {
				out["acodec"] = normCodec(asStr(s["codec_name"]))
				setNum(out, "channels", s["channels"], true)
				setNum(out, "samplerate", s["sample_rate"], true)
				for k, v := range st {
					if _, ok := tags[k]; !ok {
						tags[k] = v
					}
				}
			}
		}
	}
	out["title"] = tags["title"]
	out["artist"] = firstNonEmpty(tags["artist"], tags["album_artist"])
	out["album"], out["genre"] = tags["album"], tags["genre"]
	setNum(out, "track", tags["track"], true)
	y := firstNonEmpty(tags["date"], tags["year"])
	if len(y) > 4 {
		y = y[:4]
	}
	setNum(out, "year", y, true)
	clean(out)
	if len(atracks) > 0 {
		out["atracks"] = atracks
	}
	if len(stracks) > 0 {
		out["stracks"] = stracks
	}
	return out
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

// ---- mediainfo --------------------------------------------------------------

func metaMediainfo(path, exe string) Meta {
	b, err := runOut(30*time.Second, exe, "--Output=JSON", path)
	if err != nil {
		return nil
	}
	var d struct {
		Media struct {
			Track []map[string]any `json:"track"`
		} `json:"media"`
	}
	if json.Unmarshal(b, &d) != nil {
		return nil
	}
	out := Meta{}
	for _, t := range d.Media.Track {
		g := func(k string) string { return asStr(t[k]) }
		switch g("@type") {
		case "General":
			setNum(out, "duration", t["Duration"], false)
			setNum(out, "bitrate", t["OverallBitRate"], true)
			out["title"] = firstNonEmpty(g("Title"), g("Track"))
			out["artist"] = firstNonEmpty(g("Performer"), g("Album_Performer"))
			out["album"], out["genre"] = g("Album"), g("Genre")
			setNum(out, "track", t["Track_Position"], true)
			y := g("Recorded_Date")
			if len(y) > 4 {
				y = y[:4]
			}
			setNum(out, "year", y, true)
		case "Video":
			if _, ok := out["vcodec"]; !ok {
				out["vcodec"] = normCodec(g("Format"))
				setNum(out, "width", t["Width"], true)
				setNum(out, "height", t["Height"], true)
			}
		case "Audio":
			if _, ok := out["acodec"]; !ok {
				out["acodec"] = normCodec(g("Format"))
				setNum(out, "channels", t["Channels"], true)
				setNum(out, "samplerate", t["SamplingRate"], true)
			}
		}
	}
	return clean(out)
}

// ---- macOS Spotlight (same data as Finder) -----------------------------------

var mdLine = regexp.MustCompile(`^\s*(kMDItem\w+)\s*=\s*(.*?);?\s*$`)

// parseMD parses the text form of mdls / "mdimport -t -d2" (an NSDictionary dump).
func parseMD(text string) map[string]any {
	d := map[string]any{}
	var key string
	var arr []string
	inArr := false
	for _, line := range strings.Split(text, "\n") {
		if inArr {
			s := strings.TrimSpace(line)
			if strings.HasPrefix(s, ")") {
				d[key], inArr = arr, false
			} else if s != "" {
				arr = append(arr, strings.Trim(strings.TrimRight(s, ","), `"`))
			}
			continue
		}
		m := mdLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		key = m[1]
		val := strings.TrimSpace(m[2])
		if strings.HasPrefix(val, "(") {
			arr, inArr = nil, true
			continue
		}
		if val == "(null)" {
			continue
		}
		d[key] = strings.Trim(val, `"`)
	}
	return d
}

func metaSpotlight(path string) Meta {
	if runtime.GOOS != "darwin" {
		return nil
	}
	b, _ := runOut(15*time.Second, "mdls", path)
	d := parseMD(string(b))
	if _, ok := d["kMDItemDurationSeconds"]; !ok {
		// folder not indexed by Spotlight -> run the importer in test mode (writes nothing to the index)
		c := command("mdimport", "-t", "-d2", path)
		out, _ := c.CombinedOutput()
		for k, v := range parseMD(string(out)) {
			d[k] = v
		}
	}
	_, hasDur := d["kMDItemDurationSeconds"]
	_, hasW := d["kMDItemPixelWidth"]
	if !hasDur && !hasW {
		return nil
	}
	var codecs []string
	switch c := d["kMDItemCodecs"].(type) {
	case []string:
		codecs = c
	case string:
		codecs = []string{c}
	}
	var vc, ac string
	for _, c := range codecs {
		n := normCodec(c)
		if contains([]string{"h264", "hevc", "mpeg4", "mpeg2video", "vc1", "vp9", "av1", "mpeg1video"}, n) && vc == "" {
			vc = n
		} else if ac == "" && n != "" {
			ac = n
		}
	}
	authors := ""
	switch a := d["kMDItemAuthors"].(type) {
	case []string:
		authors = strings.Join(a, ", ")
	case string:
		authors = a
	}
	out := Meta{"vcodec": vc, "acodec": ac, "title": asStr(d["kMDItemTitle"]), "artist": authors,
		"album": asStr(d["kMDItemAlbum"]), "genre": asStr(d["kMDItemMusicalGenre"])}
	setNum(out, "duration", d["kMDItemDurationSeconds"], false)
	setNum(out, "width", d["kMDItemPixelWidth"], true)
	setNum(out, "height", d["kMDItemPixelHeight"], true)
	setNum(out, "channels", d["kMDItemAudioChannelCount"], true)
	setNum(out, "samplerate", d["kMDItemAudioSampleRate"], true)
	setNum(out, "track", d["kMDItemAudioTrackNumber"], true)
	setNum(out, "year", d["kMDItemRecordingYear"], true)
	if tbr, ok := num(d["kMDItemTotalBitRate"]); ok {
		if tbr < 100000 {
			tbr *= 1000
		}
		out["bitrate"] = math.Trunc(tbr)
	}
	return clean(out)
}

// ---- built-in reader for Matroska (MKV/WebM) and MP4/MOV ----------------------

type rdr struct {
	f   *os.File
	pos int64
}

func (r *rdr) read(n int64) []byte {
	if n < 0 || n > 1<<24 {
		panic(io.ErrUnexpectedEOF)
	}
	b := make([]byte, n)
	k, _ := r.f.ReadAt(b, r.pos)
	r.pos += int64(k)
	if int64(k) < n {
		panic(io.ErrUnexpectedEOF)
	}
	return b
}

func (r *rdr) vint(keepMarker bool) (uint64, bool) {
	first := r.read(1)[0]
	mask, length := byte(0x80), 1
	for length <= 8 && first&mask == 0 {
		mask >>= 1
		length++
	}
	if length > 8 {
		panic(io.ErrUnexpectedEOF)
	}
	val := uint64(first)
	if !keepMarker {
		val = uint64(first & (mask - 1))
	}
	for _, c := range r.read(int64(length - 1)) {
		val = val<<8 | uint64(c)
	}
	return val, !keepMarker && val == (1<<(7*uint(length)))-1
}

type elem struct {
	id         uint64
	start, end int64
}

func (r *rdr) elements(end int64, f func(e elem) bool) {
	for r.pos < end {
		id, _ := r.vint(true)
		size, unknown := r.vint(false)
		e := elem{id, r.pos, r.pos + int64(size)}
		if unknown {
			e.end = end
		}
		if !f(e) {
			return
		}
		r.pos = e.end
	}
}

func beUint(b []byte) uint64 {
	var v uint64
	for _, c := range b {
		v = v<<8 | uint64(c)
	}
	return v
}

func beFloat(b []byte) float64 {
	switch len(b) {
	case 4:
		return float64(math.Float32frombits(binary.BigEndian.Uint32(b)))
	case 8:
		return math.Float64frombits(binary.BigEndian.Uint64(b))
	}
	return 0
}

func cstr(b []byte) string { return string(bytes.SplitN(b, []byte{0}, 2)[0]) }

func metaMKV(path string) (out Meta) {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	defer func() {
		if recover() != nil {
			out = nil
		}
	}()
	st, _ := f.Stat()
	r := &rdr{f: f}
	out = Meta{}
	scale, duration := 1000000.0, 0.0
	r.elements(st.Size(), func(e elem) bool {
		if e.id != 0x18538067 { // Segment
			return true
		}
		r.elements(e.end, func(e2 elem) bool {
			switch e2.id {
			case 0x1549A966: // Info
				r.elements(e2.end, func(e3 elem) bool {
					n := e3.end - e3.start
					switch e3.id {
					case 0x2AD7B1:
						scale = float64(beUint(r.read(n)))
					case 0x4489:
						duration = beFloat(r.read(n))
					case 0x7BA9:
						out["title"] = cstr(r.read(n))
					}
					return true
				})
			case 0x1654AE6B: // Tracks
				r.elements(e2.end, func(e3 elem) bool {
					if e3.id != 0xAE {
						return true
					}
					t := map[string]any{}
					r.elements(e3.end, func(e4 elem) bool {
						n := e4.end - e4.start
						switch e4.id {
						case 0x83:
							t["type"] = beUint(r.read(n))
						case 0x86:
							t["codec"] = cstr(r.read(n))
						case 0xE0, 0xE1:
							r.elements(e4.end, func(e5 elem) bool {
								m := e5.end - e5.start
								switch e5.id {
								case 0xB0:
									t["width"] = float64(beUint(r.read(m)))
								case 0xBA:
									t["height"] = float64(beUint(r.read(m)))
								case 0x9F:
									t["channels"] = float64(beUint(r.read(m)))
								case 0xB5:
									t["samplerate"] = math.Trunc(beFloat(r.read(m)))
								}
								return true
							})
						}
						return true
					})
					if t["type"] == uint64(1) && out["vcodec"] == nil {
						out["vcodec"], out["width"], out["height"] = normCodec(asStr(t["codec"])), t["width"], t["height"]
					} else if t["type"] == uint64(2) && out["acodec"] == nil {
						out["acodec"], out["channels"], out["samplerate"] = normCodec(asStr(t["codec"])), t["channels"], t["samplerate"]
					}
					return true
				})
			case 0x1F43B675: // Cluster: media data -> done
				return false
			}
			return true
		})
		return false
	})
	if duration > 0 {
		out["duration"] = duration * scale / 1e9
	}
	if len(out) == 0 {
		return nil
	}
	return clean(out)
}

func metaMP4(path string) (out Meta) {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	defer func() {
		if recover() != nil {
			out = nil
		}
	}()
	st, _ := f.Stat()
	r := &rdr{f: f}
	boxes := func(end int64, fn func(typ string, s, e int64) bool) {
		for r.pos+8 <= end {
			start := r.pos
			h := r.read(8)
			size := int64(binary.BigEndian.Uint32(h))
			typ := string(h[4:8])
			if size == 1 {
				size = int64(binary.BigEndian.Uint64(r.read(8)))
			} else if size == 0 {
				size = end - start
			}
			if size < 8 {
				return
			}
			if !fn(typ, r.pos, start+size) {
				return
			}
			r.pos = start + size
		}
	}
	out = Meta{}
	boxes(st.Size(), func(typ string, s, e int64) bool {
		if typ != "moov" {
			return true
		}
		boxes(e, func(t2 string, s2, e2 int64) bool {
			switch t2 {
			case "mvhd":
				ver := r.read(4)[0]
				var ts, dur float64
				if ver == 1 {
					r.read(16)
					b := r.read(12)
					ts, dur = float64(binary.BigEndian.Uint32(b)), float64(binary.BigEndian.Uint64(b[4:]))
				} else {
					r.read(8)
					b := r.read(8)
					ts, dur = float64(binary.BigEndian.Uint32(b)), float64(binary.BigEndian.Uint32(b[4:]))
				}
				if ts > 0 {
					out["duration"] = dur / ts
				}
			case "trak":
				info := map[string]any{}
				stack := [][2]int64{{s2, e2}}
				for len(stack) > 0 {
					top := stack[len(stack)-1]
					stack = stack[:len(stack)-1]
					r.pos = top[0]
					boxes(top[1], func(t3 string, s3, e3 int64) bool {
						switch t3 {
						case "mdia", "minf", "stbl":
							stack = append(stack, [2]int64{s3, e3})
						case "tkhd":
							r.pos = e3 - 8
							b := r.read(8)
							info["width"] = float64(binary.BigEndian.Uint32(b) >> 16)
							info["height"] = float64(binary.BigEndian.Uint32(b[4:]) >> 16)
						case "hdlr":
							r.read(8)
							info["handler"] = string(r.read(4))
						case "stsd":
							r.read(12)
							info["codec"] = string(r.read(4))
							r.read(16)
							b := r.read(12)
							info["channels"] = float64(binary.BigEndian.Uint16(b))
							info["samplerate"] = float64(binary.BigEndian.Uint32(b[8:]) >> 16)
						}
						return true
					})
				}
				if info["handler"] == "vide" && out["vcodec"] == nil {
					out["vcodec"], out["width"], out["height"] = normCodec(asStr(info["codec"])), info["width"], info["height"]
				} else if info["handler"] == "soun" && out["acodec"] == nil {
					out["acodec"], out["channels"], out["samplerate"] = normCodec(asStr(info["codec"])), info["channels"], info["samplerate"]
				}
			}
			return true
		})
		return false
	})
	if len(out) == 0 {
		return nil
	}
	return clean(out)
}

func metaInternal(path string) Meta {
	switch extOf(path) {
	case "mkv", "webm", "mka":
		return metaMKV(path)
	case "mp4", "m4v", "m4a", "mov", "3gp":
		return metaMP4(path)
	}
	return nil
}

func findTool(cfg *Config, key, name string) string {
	if p := cfg.Str(key); p != "" && exists(p) {
		return p
	}
	names := []string{name}
	if runtime.GOOS == "windows" {
		names = []string{name + ".exe"}
	}
	for _, n := range names {
		if p, err := exec.LookPath(n); err == nil {
			return p
		}
	}
	// launchd/autostart has a minimal PATH, so look in the usual places too
	for _, d := range []string{"/opt/homebrew/bin", "/usr/local/bin", "/usr/bin"} {
		if c := filepath.Join(d, name); exists(c) {
			return c
		}
	}
	return ""
}
