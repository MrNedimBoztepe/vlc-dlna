package main

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type App struct {
	cfg       *Config
	port      int
	ip        string
	token     string
	lib       *Library
	viewsMu   sync.Mutex
	views     map[string]*Library // share path -> library that sees only that share ("" = none)
	meta      *MetaStore
	watch     *WatchStore
	renderers *RendererRegistry
	streams   *Streams
	thumbs    *Thumbs
	events    *Events
	ssdp      *SSDP
	started   time.Time
	scpd      map[string]string
	icons     map[int][]byte

	treeMu      sync.Mutex
	treeChecked time.Time
	treeSig     string
	treeBusy    bool
}

func NewApp(cfg *Config, port int, ip string) *App {
	a := &App{cfg: cfg, port: port, ip: ip, token: LoadToken(), started: time.Now()}
	a.lib = NewLibrary(cfg)
	a.meta = NewMetaStore(cfg, a.lib)
	a.lib.Meta = a.meta
	a.watch = NewWatchStore(cfg)
	a.lib.Watch = a.watch
	a.renderers = NewRendererRegistry(cfg)
	a.renderers.localIPs[ip] = true
	a.streams = NewStreams()
	a.thumbs = NewThumbs(cfg)
	a.events = NewEvents()
	a.ssdp = NewSSDP(a)
	a.scpd = map[string]string{}
	for k, v := range SCPD {
		a.scpd[k] = buildSCPD(v)
	}
	a.icons = map[int][]byte{48: pngIcon(48), 120: pngIcon(120)}
	return a
}

// bump invalidates the main library and every per-device view, which all share one update ID.
func (a *App) bump() int64 {
	uid := a.lib.Bump()
	a.viewsMu.Lock()
	for _, v := range a.views {
		v.Bump()
		v.updateID.Store(uid)
	}
	a.viewsMu.Unlock()
	return uid
}

// deviceShare is the share a LAN device may see with share_per_device: its own, else the default, else none ("").
func (a *App) deviceShare(mac string) string {
	m := a.cfg.Map("device_shares")
	want := asStr(m["default"])
	if v, ok := m[mac]; ok && mac != "" {
		want = asStr(v)
	}
	for _, s := range a.lib.Shares() {
		if s.Path == want {
			return want
		}
	}
	return ""
}

// deviceLib is the library a LAN device sees: one share or nothing.
func (a *App) deviceLib(ip string) *Library {
	share := a.deviceShare(macFor(ip))
	a.viewsMu.Lock()
	defer a.viewsMu.Unlock()
	if v := a.views[share]; v != nil {
		return v
	}
	shares := []any{}
	if share != "" {
		shares = []any{share}
	}
	v := NewLibrary(a.cfg.WithShares(shares))
	v.Meta, v.Watch = a.meta, a.watch
	v.updateID.Store(a.lib.UpdateID())
	if a.views == nil {
		a.views = map[string]*Library{}
	}
	a.views[share] = v
	return v
}

func (a *App) Changed(containerIDs ...string) {
	uid := a.bump()
	props := []prop{{"SystemUpdateID", strconv.FormatInt(uid, 10)}}
	if len(containerIDs) > 0 {
		var parts []string
		for _, c := range containerIDs {
			parts = append(parts, fmt.Sprintf("%s,%d", c, uid))
		}
		props = append(props, prop{"ContainerUpdateIDs", strings.Join(parts, ",")})
	}
	a.events.Notify("cds", props)
}

func (a *App) Description() string {
	var icons, services strings.Builder
	for _, s := range []int{48, 120} {
		fmt.Fprintf(&icons, "<icon><mimetype>image/png</mimetype><width>%d</width><height>%d</height><depth>24</depth><url>/icon/%d.png</url></icon>", s, s, s)
	}
	for _, s := range [][3]string{{CDS, "urn:upnp-org:serviceId:ContentDirectory", "cds"},
		{CMS, "urn:upnp-org:serviceId:ConnectionManager", "cms"},
		{MRR, "urn:microsoft.com:serviceId:X_MS_MediaReceiverRegistrar", "mrr"}} {
		fmt.Fprintf(&services, "<service><serviceType>%s</serviceType><serviceId>%s</serviceId><SCPDURL>/%s.xml</SCPDURL><controlURL>/ctl/%s</controlURL><eventSubURL>/evt/%s</eventSubURL></service>",
			s[0], s[1], s[2], s[2], s[2])
	}
	u := a.cfg.Str("uuid")
	return `<?xml version="1.0" encoding="utf-8"?>` +
		`<root xmlns="urn:schemas-upnp-org:device-1-0" xmlns:dlna="urn:schemas-dlna-org:device-1-0" xmlns:sec="http://www.sec.co.kr/dlna">` +
		"<specVersion><major>1</major><minor>0</minor></specVersion><device>" +
		"<deviceType>" + DEVICE_TYPE + "</deviceType><friendlyName>" + xesc(a.cfg.Str("name")) + "</friendlyName>" +
		"<manufacturer>VLC-DLNA</manufacturer><modelDescription>DLNA/UPnP media server for VLC</modelDescription>" +
		"<modelName>VLC-DLNA</modelName><modelNumber>" + VERSION + "</modelNumber>" +
		"<serialNumber>" + u[:min(8, len(u))] + "</serialNumber><UDN>uuid:" + u + "</UDN>" +
		"<dlna:X_DLNADOC>DMS-1.50</dlna:X_DLNADOC>" +
		"<sec:ProductCap>smi,DCM10,getMediaInfo.sec,getCaptionInfo.sec</sec:ProductCap>" +
		"<sec:X_ProductCap>smi,DCM10,getMediaInfo.sec,getCaptionInfo.sec</sec:X_ProductCap>" +
		fmt.Sprintf("<presentationURL>http://%s:%d/web</presentationURL>", a.ip, a.port) +
		"<iconList>" + icons.String() + "</iconList><serviceList>" + services.String() + "</serviceList></device></root>"
}

func (a *App) SourceProtocols() string {
	set := map[string]bool{"video/x-mkv": true}
	for _, m := range []map[string]string{VIDEO, AUDIO, IMAGE} {
		for _, v := range m {
			set[v] = true
		}
	}
	mimes := sortedKeys(set)
	var out []string
	for _, m := range mimes {
		out = append(out, "http-get:*:"+m+":*")
	}
	return strings.Join(out, ",")
}

// ---- DIDL ----

func (a *App) DIDL(entries []*Entry, base string, r *Renderer) string {
	var b strings.Builder
	b.WriteString(`<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/" xmlns:dc="http://purl.org/dc/elements/1.1/" ` +
		`xmlns:upnp="urn:schemas-upnp-org:metadata-1-0/upnp/" xmlns:dlna="urn:schemas-dlna-org:metadata-1-0/" xmlns:sec="http://www.sec.co.kr/">`)
	for _, e := range entries {
		b.WriteString(a.didlEntry(e, base, r))
	}
	b.WriteString("</DIDL-Lite>")
	return b.String()
}

func (a *App) canDelete(e *Entry) bool {
	return e.Deletable && a.cfg.Bool("allow_delete") && a.cfg.Bool("delete_via_upnp") && e.Variant == ""
}

type resource struct {
	url, pi string
	attrs   [][2]string
}

func qid(id string) string { return url.PathEscape(id) }

func (a *App) resources(e *Entry, base string, r *Renderer) ([]resource, bool) {
	if e.URL != "" {
		return []resource{{e.URL, "http-get:*:" + e.Mime + ":*", nil}}, false
	}
	ext, meta := extOf(e.Path), e.Meta
	plan := a.PlanStream(e, r)
	oid := qid(e.ID)
	var attrs [][2]string
	if d := meta.F("duration"); d > 0 {
		attrs = append(attrs, [2]string{"duration", fmtDuration(d - plan.offset)})
	}
	if !plan.transcode {
		attrs = append(attrs, [2]string{"size", strconv.FormatInt(e.Size, 10)})
		if meta.I("width") > 0 && meta.I("height") > 0 {
			attrs = append(attrs, [2]string{"resolution", fmt.Sprintf("%dx%d", meta.I("width"), meta.I("height"))})
		}
		if br := meta.I("bitrate"); br > 0 {
			attrs = append(attrs, [2]string{"bitrate", strconv.Itoa(br / 8)}) // UPnP: bytes per second
		}
		if c := meta.I("channels"); c > 0 {
			attrs = append(attrs, [2]string{"nrAudioChannels", strconv.Itoa(c)})
		}
		if s := meta.I("samplerate"); s > 0 {
			attrs = append(attrs, [2]string{"sampleFrequency", strconv.Itoa(s)})
		}
		return []resource{{base + "/media/" + oid + "/" + url.PathEscape(filepath.Base(e.Path)),
			"http-get:*:" + r.Mime(ext) + ":" + dlnaFeatures(e.Kind, DLNA_PN[ext], false), attrs}}, false
	}
	if e.Kind == "video" {
		attrs = append(attrs, [2]string{"nrAudioChannels", "2"})
		return []resource{{base + "/transcode/" + oid + "/stream.ts",
			"http-get:*:video/mpeg:" + dlnaFeatures(e.Kind, "", true), attrs}}, true
	}
	attrs = append(attrs, [2]string{"nrAudioChannels", "2"}, [2]string{"sampleFrequency", "44100"})
	return []resource{{base + "/transcode/" + oid + "/stream.mp3",
		"http-get:*:audio/mpeg:" + dlnaFeatures(e.Kind, "MP3", true), attrs}}, true
}

func (a *App) didlEntry(e *Entry, base string, r *Renderer) string {
	oid := e.ID
	if e.Container {
		art := ""
		if e.Cover != "" && a.cfg.Bool("thumbnails") {
			art = fmt.Sprintf(`<upnp:albumArtURI dlna:profileID="JPEG_TN">%s/thumb/%s.jpg</upnp:albumArtURI>`, base, qid(oid))
		}
		return fmt.Sprintf(`<container id="%s" parentID="%s" childCount="%d" restricted="1" searchable="1"><dc:title>%s</dc:title><upnp:class>%s</upnp:class>%s</container>`,
			xattr(oid), xattr(e.Parent), e.Count, xesc(e.Title), e.Cls, art)
	}
	res, transcoded := a.resources(e, base, r)
	cls := UPNP_CLASS[e.Kind]
	if cls == "" {
		cls = "object.item"
	}
	parts := []string{"<dc:title>" + xesc(e.Title) + "</dc:title>", "<upnp:class>" + cls + "</upnp:class>"}
	m := e.Meta
	if y := m.I("year"); y > 0 {
		parts = append(parts, fmt.Sprintf("<dc:date>%04d-01-01</dc:date>", y))
	} else if e.Mtime > 0 {
		parts = append(parts, "<dc:date>"+time.Unix(int64(e.Mtime), 0).Format("2006-01-02T15:04:05")+"</dc:date>")
	}
	if s := m.S("artist"); s != "" {
		parts = append(parts, "<upnp:artist>"+xesc(s)+"</upnp:artist><dc:creator>"+xesc(s)+"</dc:creator>")
	}
	if s := m.S("album"); s != "" {
		parts = append(parts, "<upnp:album>"+xesc(s)+"</upnp:album>")
	}
	if s := m.S("genre"); s != "" {
		parts = append(parts, "<upnp:genre>"+xesc(s)+"</upnp:genre>")
	}
	if t := m.I("track"); t > 0 {
		parts = append(parts, fmt.Sprintf("<upnp:originalTrackNumber>%d</upnp:originalTrackNumber>", t))
	}
	if e.Watch == "watched" {
		w, _ := a.watch.Get(e.Path)
		parts = append(parts, fmt.Sprintf("<upnp:playbackCount>%d</upnp:playbackCount>", max(1, w.Count)))
	}
	q := qid(oid)
	thumb := ""
	if a.cfg.Bool("thumbnails") && e.URL == "" && (e.Kind == "video" || e.Kind == "image" || e.Cover != "") {
		thumb = base + "/thumb/" + q + ".jpg"
		parts = append(parts, `<upnp:albumArtURI dlna:profileID="JPEG_TN">`+xesc(thumb)+"</upnp:albumArtURI>")
	}
	for _, rs := range res {
		at := ""
		for _, kv := range rs.attrs {
			at += fmt.Sprintf(` %s="%s"`, kv[0], xattr(kv[1]))
		}
		parts = append(parts, fmt.Sprintf(`<res protocolInfo="%s"%s>%s</res>`, xattr(rs.pi), at, xesc(rs.url)))
	}
	if e.Kind == "video" && !transcoded && r.ExternalSubs {
		for i, s := range e.Subs {
			sx := extOf(s)
			surl := fmt.Sprintf("%s/sub/%s/%d.%s", base, q, i, sx)
			if i == 0 {
				parts = append(parts, fmt.Sprintf(`<sec:CaptionInfoEx sec:type="%s">%s</sec:CaptionInfoEx>`, sx, xesc(surl)))
			}
			mt := SUBS[sx]
			if mt == "" {
				mt = "text/plain"
			}
			parts = append(parts, fmt.Sprintf(`<res protocolInfo="http-get:*:%s:*">%s</res>`, mt, xesc(surl)))
		}
	}
	if thumb != "" && e.Kind == "video" {
		parts = append(parts, `<res protocolInfo="http-get:*:image/jpeg:DLNA.ORG_PN=JPEG_TN">`+xesc(thumb)+"</res>")
	}
	restricted := "1"
	if a.canDelete(e) {
		restricted = "0"
	}
	return fmt.Sprintf(`<item id="%s" parentID="%s" restricted="%s">%s</item>`, xattr(oid), xattr(e.Parent), restricted, strings.Join(parts, ""))
}

// ---- Library tree for the VLC sidebar (Lua has no JSON parser) ----
// Lines: "N<TAB>depth<TAB>title" for folders, "I<TAB>depth<TAB>title<TAB>path<TAB>seconds" for files.

func oneLine(s string) string { return strings.NewReplacer("\t", " ", "\n", " ").Replace(s) }

func (a *App) LibraryTree() string {
	l := a.lib
	g := l.libraryGroups()
	var out []string
	node := func(d int, title string) { out = append(out, fmt.Sprintf("N\t%d\t%s", d, oneLine(title))) }
	item := func(d int, title, path string, dur float64) {
		out = append(out, fmt.Sprintf("I\t%d\t%s\t%s\t%d", d, oneLine(title), path, int(dur)))
	}
	files := func(d int, entries []*idxEntry, full bool) {
		for _, e := range entries {
			t := e.LibTitle
			if full && e.LibFull != "" {
				t = e.LibFull
			}
			if t == "" {
				t = filepath.Base(e.Path)
			}
			m := a.meta.Get(e.Path, e.Size, e.Mtime, false)
			if e.Kind == "video" && a.cfg.Bool("mark_watched") && a.watch.State(e.Path) == "watched" {
				t = "✓ " + t
			}
			item(d, t, e.Path, m.F("duration"))
		}
	}
	tracks := func(d int, ts []audioTrack) {
		for _, t := range ts {
			title := ""
			if a.cfg.Bool("music_tag_titles") {
				title = t.meta.S("title")
			}
			item(d, firstNonEmpty(title, stem(t.path)), t.path, t.meta.F("duration"))
		}
	}
	if len(g.videos) > 0 {
		node(0, "Videos")
		for _, v := range LIB_VIDEO_VIEWS {
			if v[0] == "MLvS" {
				if len(g.series) == 0 {
					continue
				}
				node(1, "Series")
				for _, k := range sortedSeries(g) {
					sh := g.series[k]
					node(2, sh.name)
					for _, n := range sortedIntKeys(sh.seasons, false) {
						node(3, fmt.Sprintf("Season %d", n))
						var eps []*idxEntry
						for _, x := range sh.seasons[n] {
							eps = append(eps, x.e)
						}
						files(4, eps, false)
					}
				}
				continue
			}
			view := l.libView(v[0], g)
			if len(view) == 0 {
				continue
			}
			node(1, fmt.Sprintf("%s (%d)", v[1], len(view)))
			files(2, view, true)
		}
	}
	if a.cfg.Bool("show_music_library") {
		if m := l.Music(); len(m.all) > 0 {
			node(0, "Music")
			for _, v := range MUSIC_VIEWS {
				node(1, v.title)
				if v.g == "" {
					tracks(2, m.all)
					continue
				}
				grp := m.group(v.g)
				for _, name := range sortedNames(grp) {
					node(2, name)
					tracks(3, grp[name])
				}
			}
		}
	}
	if len(g.photos) > 0 {
		node(0, "Photos")
		for _, y := range sortedIntKeys(g.years, true) {
			node(1, strconv.Itoa(y))
			for _, mo := range sortedIntKeys(g.years[y], false) {
				node(2, MONTHS[mo-1])
				files(3, g.years[y][mo], true)
			}
		}
	}
	return strings.Join(out, "\n")
}

// TreeVersion fingerprints the folders for the VLC sidebar. Answers at once with the last value and
// checks at most every 5 s in the background, because macOS can slow down walking an external drive
// for up to ~40 s right after a change. Deliberately ignores watch status, otherwise VLC would
// collapse the tree after every movie.
func (a *App) TreeVersion() string {
	a.treeMu.Lock()
	defer a.treeMu.Unlock()
	if time.Since(a.treeChecked) >= 5*time.Second && !a.treeBusy {
		a.treeBusy = true
		go a.checkTree()
	}
	return a.treeSig
}

func (a *App) checkTree() {
	nw := a.lib.DirSignature()
	a.treeMu.Lock()
	old := a.treeSig
	a.treeMu.Unlock()
	if old != "" && nw != old {
		a.Changed("0")         // DLNA devices learn about it too
		a.lib.MediaIndex(true) // tree.txt already has the new state afterwards
	}
	a.treeMu.Lock()
	a.treeSig, a.treeChecked, a.treeBusy = nw, time.Now(), false
	a.treeMu.Unlock()
}

func (a *App) MetaStatus() map[string]any {
	tools := a.meta.Tools()
	var g *groups
	if len(a.cfg.List("shares")) > 0 {
		g = a.lib.libraryGroups()
	} else {
		g = &groups{series: map[string]*series{}}
	}
	eng, exe := a.Engine()
	engine := "none"
	if eng != "" {
		engine = eng
		if eng == "ffmpeg" && a.cfg.Bool("hw_accel") && ffmpegHas(exe, "-encoders", "h264_videotoolbox") {
			engine += " + VideoToolbox"
		}
	}
	var srcs []string
	a.meta.lastSource.Range(func(k, v any) bool {
		srcs = append(srcs, fmt.Sprintf("%s %d", k, v.(interface{ Load() int64 }).Load()))
		return true
	})
	sort.Strings(srcs)
	bySrc := strings.Join(srcs, ", ")
	if bySrc == "" {
		bySrc = "-"
	}
	watched := 0
	a.watch.mu.Lock()
	for _, w := range a.watch.mem {
		if w.Played {
			watched++
		}
	}
	a.watch.mu.Unlock()
	spot := "0"
	if tools["spotlight"] != "" {
		spot = "1"
	}
	return map[string]any{"source": a.cfg.Str("metadata_source"), "engine": engine,
		"ffmpeg": findTool(a.cfg, "ffmpeg_path", "ffmpeg"), "ffprobe": tools["ffprobe"],
		"mediainfo": tools["mediainfo"], "spotlight": spot, "indexed": a.meta.Count(),
		"pending": a.meta.Pending(), "failed": a.meta.failed.Load(), "by_source": bySrc,
		"videos": len(g.videos), "movies": len(g.movies), "series": len(g.series), "photos": len(g.photos),
		"music": len(a.lib.Music().all), "watched": watched}
}

// ---- Deleting ----

func (a *App) Delete(lib *Library, oid, path string) (bool, string) {
	if !a.cfg.Bool("allow_delete") {
		return false, "Deleting is disabled in the settings"
	}
	if oid != "" {
		e := lib.Get(oid)
		if e == nil || e.Container || e.Path == "" {
			return false, "Object not found or not deletable"
		}
		path = e.Path
	}
	if path == "" {
		return false, "No path"
	}
	path = realPath(path)
	key, rel, ok := lib.Locate(path)
	if !ok || !isFile(path) {
		return false, "File is not inside a shared folder"
	}
	victims := []string{path}
	if a.cfg.Bool("delete_sidecars") && mediaKind(path) == "video" {
		victims = append(victims, a.lib.Sidecars(path, nil)...)
	}
	stopped := a.streams.StopPath(path)
	if stopped > 0 && runtime.GOOS == "windows" {
		time.Sleep(500 * time.Millisecond) // Windows: the file handle must be released first
	}
	mode := a.cfg.Str("delete_mode")
	var errs []string
	for _, v := range victims {
		var err error
		if mode == "permanent" {
			err = os.Remove(v)
		} else {
			err = moveToTrash(v)
		}
		if err != nil {
			errs = append(errs, filepath.Base(v)+": "+err.Error())
			logf("ERROR", "Delete failed %s: %v", v, err)
		} else {
			logf("INFO", "Deleted (%s): %s", mode, v)
			if v == path { // keep watch status and metadata if the file stays
				a.thumbs.Drop(path)
				a.meta.Drop(path)
				a.watch.Drop(path)
			}
		}
	}
	prel := filepath.Dir(rel)
	if prel == "." {
		prel = ""
	}
	a.Changed(makeID("S", key, prel), makeID("T", key, prel), "R")
	if len(errs) > 0 {
		return false, strings.Join(errs, "; ")
	}
	where := "moved to the trash"
	if mode == "permanent" {
		where = "deleted permanently"
	}
	msg := filepath.Base(path) + " " + where
	if stopped > 0 {
		msg += fmt.Sprintf(" (%d stream(s) stopped)", stopped)
	}
	return true, msg
}

// ---- Transcoding: what to stream (audio track, subtitles, resume, copy video) ----

type subChoice struct {
	kind  string // "file" or "emb"
	file  string
	idx   int
	codec string
	lang  string
}

type Plan struct {
	audio     int // -1 = default
	sub       *subChoice
	offset    float64
	copyVideo bool
	transcode bool
	why       []string
}

var IMAGE_SUB_CODECS = map[string]bool{"hdmv_pgs_subtitle": true, "dvd_subtitle": true, "dvb_subtitle": true,
	"xsub": true, "pgssub": true, "dvdsub": true}

func (a *App) PlanStream(e *Entry, r *Renderer) *Plan {
	meta := e.Meta
	variant := e.Variant
	if variant == "" {
		variant = "none"
	}
	p := &Plan{audio: -1}
	if strings.HasPrefix(variant, "resume:") {
		if f, err := strconv.ParseFloat(variant[7:], 64); err == nil && f > 0 {
			p.offset = f
		}
		variant = "none"
		p.why = append(p.why, "Resume")
	}
	at, st := meta.Tracks("atracks"), meta.Tracks("stracks")
	switch {
	case strings.HasPrefix(variant, "sub:"):
		f := filepath.Join(filepath.Dir(e.Path), variant[4:])
		p.sub = &subChoice{kind: "file", file: f, lang: subFileLang(f)}
	case strings.HasPrefix(variant, "esub:"):
		i, _ := strconv.Atoi(variant[5:])
		s := &subChoice{kind: "emb", idx: i}
		if i < len(st) {
			s.codec, s.lang = asStr(st[i]["codec"]), asStr(st[i]["lang"])
		}
		p.sub = s
	case strings.HasPrefix(variant, "atrack:"):
		if i, err := strconv.Atoi(variant[7:]); err == nil {
			p.audio = i
		}
	case e.Kind == "video" && r.vcodecs != nil:
		// automatic only for TVs & co.; VLC/Kodi/BubbleUPnP pick tracks themselves
		aprefs := langList(a.cfg.Str("audio_languages"))
		ai := chooseAudio(at, aprefs)
		def := defaultAudio(at)
		if ai >= 0 && ai != def && a.cfg.Bool("language_transcode") {
			p.audio = ai
			p.why = append(p.why, "Audio "+langName(asStr(at[ai]["lang"])))
		}
		alang := ""
		if len(at) > 0 {
			i := def
			if ai >= 0 {
				i = ai
			}
			if i < len(at) {
				alang = asStr(at[i]["lang"])
			}
		}
		s := chooseSubtitle(a.cfg.Str("subtitle_mode"), alang, aprefs, langList(a.cfg.Str("subtitle_languages")), e.Subs, st)
		if s != nil && !(s.kind == "file" && r.ExternalSubs) {
			p.sub = s
			p.why = append(p.why, "Subtitles "+langName(s.lang))
		}
	}
	tc := a.cfg.Map("transcode")
	p.copyVideo = e.Kind == "video" && a.cfg.Bool("smart_transcode") && r.VideoOK(meta) && p.sub == nil &&
		meta.I("height") <= asInt(tc["max_height"]) && meta.I("width") <= asInt(tc["max_width"])
	var smart Meta
	if a.cfg.Bool("smart_transcode") {
		smart = meta
	}
	p.transcode = e.Kind != "image" && (e.Variant != "" || p.audio >= 0 || p.sub != nil || !r.Supports(e.Kind, extOf(e.Path), smart))
	return p
}

func (a *App) Engine() (string, string) {
	ff := findTool(a.cfg, "ffmpeg_path", "ffmpeg")
	if e := a.cfg.Str("transcode_engine"); (e == "auto" || e == "ffmpeg") && ff != "" {
		return "ffmpeg", ff
	}
	if vlc := findVLC(a.cfg); vlc != "" {
		return "vlc", vlc
	}
	if ff != "" {
		return "ffmpeg", ff
	}
	return "", ""
}

func (a *App) TranscodeArgs(path, kind string, p *Plan, start float64, meta Meta, r *Renderer) []string {
	eng, exe := a.Engine()
	if eng == "ffmpeg" && p.sub != nil && (p.sub.kind == "file" || !IMAGE_SUB_CODECS[p.sub.codec]) && !ffmpegHas(exe, "-filters", "subtitles") {
		// ffmpeg without libass (e.g. Homebrew) cannot burn in text subtitles -> VLC takes over
		if vlc := findVLC(a.cfg); vlc != "" {
			return a.vlcArgs(vlc, path, kind, p, start)
		}
	}
	switch eng {
	case "ffmpeg":
		return a.ffmpegArgs(exe, path, kind, p, start, meta, r)
	case "vlc":
		return a.vlcArgs(exe, path, kind, p, start)
	}
	return nil
}

func (a *App) vlcArgs(vlc, path, kind string, p *Plan, start float64) []string {
	t := a.cfg.Map("transcode")
	args := vlcBaseArgs(vlc)
	if pos := p.offset + start; pos > 0 {
		args = append(args, fmt.Sprintf("--start-time=%.3f", pos))
	}
	if p.sub != nil && p.sub.kind == "file" {
		args = append(args, "--sub-file="+p.sub.file)
	} else if p.sub != nil {
		args = append(args, fmt.Sprintf("--sub-track=%d", p.sub.idx))
	}
	if p.audio >= 0 {
		args = append(args, fmt.Sprintf("--audio-track=%d", p.audio))
	}
	var sout string
	switch {
	case kind == "video" && p.copyVideo:
		// picture fits the device -> pass it through, only convert the audio (fast, lossless)
		sout = fmt.Sprintf("#transcode{acodec=%s,ab=%d,channels=2,samplerate=48000}:std{access=file,mux=ts,dst=-}",
			asStr(t["audio_codec"]), asInt(t["audio_bitrate"]))
	case kind == "video":
		ov := ""
		if p.sub != nil {
			ov = ",soverlay"
		}
		sout = fmt.Sprintf("#transcode{vcodec=h264,venc=x264{preset=%s,profile=high,level=41,keyint=50},vb=%d,maxwidth=%d,maxheight=%d,acodec=%s,ab=%d,channels=2,samplerate=48000%s}:std{access=file,mux=ts,dst=-}",
			asStr(t["x264_preset"]), asInt(t["video_bitrate"]), asInt(t["max_width"]), asInt(t["max_height"]),
			asStr(t["audio_codec"]), asInt(t["audio_bitrate"]), ov)
	default:
		sout = fmt.Sprintf("#transcode{vcodec=none,acodec=%s,ab=%d,channels=2,samplerate=44100}:std{access=file,mux=raw,dst=-}",
			asStr(t["audio_only_codec"]), asInt(t["audio_only_bitrate"]))
		args = append(args, "--no-video")
	}
	return append(args, "--sout", sout, path, "vlc://quit")
}

func (a *App) ffmpegArgs(ff, path, kind string, p *Plan, start float64, meta Meta, r *Renderer) []string {
	t := a.cfg.Map("transcode")
	pos := p.offset + start
	args := []string{ff, "-hide_banner", "-loglevel", "error", "-nostdin"}
	if pos > 0 {
		args = append(args, "-ss", fmt.Sprintf("%.3f", pos))
	}
	args = append(args, "-i", path)
	if kind != "video" {
		return append(args, "-vn", "-map", "0:a:0", "-c:a", "libmp3lame", "-b:a", fmt.Sprintf("%dk", asInt(t["audio_only_bitrate"])),
			"-ac", "2", "-f", "mp3", "pipe:1")
	}
	at := meta.Tracks("atracks")
	aidx := p.audio
	if aidx < 0 {
		aidx = defaultAudio(at)
	}
	vmap := "0:v:0"
	var filt, vopts []string
	if p.copyVideo {
		vopts = []string{"-c:v", "copy"}
	} else {
		var chain []string
		overlay := -1
		if s := p.sub; s != nil && (s.kind == "file" || !IMAGE_SUB_CODECS[s.codec]) {
			src := path
			if s.kind == "file" {
				src = s.file
			}
			opt := "subtitles=filename='" + ffEscape(safeLink(src)) + "'"
			if s.kind == "emb" {
				opt += fmt.Sprintf(":si=%d", s.idx)
			}
			// after -ss the subtitles filter only knows time 0 -> shift timestamps briefly
			if pos > 0 {
				chain = append(chain, fmt.Sprintf("setpts=PTS+%.3f/TB", pos), opt, "setpts=PTS-STARTPTS")
			} else {
				chain = append(chain, opt)
			}
		} else if s != nil {
			overlay = s.idx
		}
		chain = append(chain, fmt.Sprintf("scale=w='min(iw,%d)':h='min(ih,%d)':force_original_aspect_ratio=decrease:force_divisible_by=2",
			asInt(t["max_width"]), asInt(t["max_height"])), "format=yuv420p")
		if overlay >= 0 { // image subtitles (Blu-ray/DVD) as overlay
			filt = []string{"-filter_complex", fmt.Sprintf("[0:v:0][0:s:%d]overlay,%s[v]", overlay, strings.Join(chain, ","))}
			vmap = "[v]"
		} else {
			filt = []string{"-vf", strings.Join(chain, ",")}
		}
		vb := asInt(t["video_bitrate"])
		rate := []string{"-b:v", fmt.Sprintf("%dk", vb), "-maxrate", fmt.Sprintf("%dk", vb*3/2), "-bufsize", fmt.Sprintf("%dk", vb*2), "-g", "50"}
		if a.cfg.Bool("hw_accel") && ffmpegHas(ff, "-encoders", "h264_videotoolbox") {
			vopts = append([]string{"-c:v", "h264_videotoolbox", "-profile:v", "high", "-allow_sw", "1"}, rate...)
		} else {
			vopts = append([]string{"-c:v", "libx264", "-preset", asStr(t["x264_preset"]), "-profile:v", "high", "-level", "4.1"}, rate...)
		}
	}
	args = append(args, filt...)
	args = append(args, "-map", vmap, "-map", fmt.Sprintf("0:a:%d?", aidx))
	args = append(args, vopts...)
	var tr map[string]any
	if aidx < len(at) {
		tr = at[aidx]
	}
	acodec := map[string]string{"a52": "ac3", "mp4a": "aac", "mpga": "mp2"}[asStr(t["audio_codec"])]
	if acodec == "" {
		acodec = "ac3"
	}
	tc := asStr(tr["codec"])
	if p.copyVideo && contains([]string{"ac3", "aac", "mp2", "mp3", "eac3"}, tc) && (r == nil || r.acodecs == nil || r.acodecs[tc]) {
		args = append(args, "-c:a", "copy")
	} else {
		ch := 2
		if acodec == "ac3" {
			ch = asInt(tr["ch"])
			if ch == 0 {
				ch = 2
			}
			ch = min(ch, 6)
		}
		args = append(args, "-c:a", acodec, "-b:a", fmt.Sprintf("%dk", asInt(t["audio_bitrate"])), "-ac", strconv.Itoa(ch), "-ar", "48000")
	}
	return append(args, "-sn", "-dn", "-muxdelay", "0", "-f", "mpegts", "pipe:1")
}

var ffCaps sync.Map

// ffmpegHas checks `ffmpeg -encoders` / `-filters` output for a name (cached).
func ffmpegHas(ff, list, name string) bool {
	key := ff + list
	v, ok := ffCaps.Load(key)
	if !ok {
		out, _ := runOut(10*time.Second, ff, "-hide_banner", list)
		v = string(out)
		ffCaps.Store(key, v)
	}
	return strings.Contains(v.(string), " "+name+" ")
}

func ffEscape(p string) string {
	p = strings.ReplaceAll(p, `\`, "/")
	for _, ch := range []string{"'", ":", ",", "[", "]", ";"} {
		p = strings.ReplaceAll(p, ch, `\`+ch)
	}
	return p
}

// safeLink gives ffmpeg filters a short path without special characters (symlink in the cache).
func safeLink(path string) string {
	d := filepath.Join(CACHE_DIR, "links")
	if os.MkdirAll(d, 0o755) != nil {
		return path
	}
	h := sha1.Sum([]byte(path))
	x := extOf(path)
	if x == "" {
		x = "x"
	}
	link := filepath.Join(d, hex.EncodeToString(h[:])[:16]+"."+x)
	if t, err := os.Readlink(link); err != nil || t != path {
		os.Remove(link)
		if os.Symlink(path, link) != nil {
			return path
		}
	}
	return link
}

func defaultAudio(at []map[string]any) int {
	for _, t := range at {
		if asBool(t["default"]) {
			return asInt(t["i"])
		}
	}
	return 0
}

func chooseAudio(at []map[string]any, prefs []string) int {
	for _, p := range prefs {
		for _, t := range at {
			if asStr(t["lang"]) == p {
				return asInt(t["i"])
			}
		}
	}
	return -1
}

// subFileLang: "Movie.de.srt" / "Movie.ger.forced.srt" -> "deu"
func subFileLang(path string) string {
	parts := strings.Split(strings.ToLower(filepath.Base(path)), ".")
	if len(parts) < 3 {
		return ""
	}
	parts = parts[1 : len(parts)-1]
	for i := len(parts) - 1; i >= 0; i-- {
		if n := normLang(parts[i]); LANG_NAMES[n] != "" {
			return n
		}
	}
	return ""
}

func chooseSubtitle(mode, audioLang string, audioPrefs, subPrefs, extSubs []string, st []map[string]any) *subChoice {
	if mode == "off" {
		return nil
	}
	foreign := audioLang != "" && !contains(audioPrefs, audioLang)
	full := mode == "always" || (mode == "auto" && foreign)
	type ext struct {
		p, l   string
		forced bool
	}
	var exts []ext
	for _, p := range extSubs {
		exts = append(exts, ext{p, subFileLang(p), strings.Contains(strings.ToLower(filepath.Base(p)), "forced")})
	}
	emb := func(t map[string]any) *subChoice {
		return &subChoice{kind: "emb", idx: asInt(t["i"]), codec: asStr(t["codec"]), lang: asStr(t["lang"])}
	}
	if full {
		for _, lang := range subPrefs {
			for _, x := range exts {
				if x.l == lang && !x.forced {
					return &subChoice{kind: "file", file: x.p, lang: x.l}
				}
			}
			for _, t := range st {
				if asStr(t["lang"]) == lang && !asBool(t["forced"]) {
					return emb(t)
				}
			}
		}
		for _, x := range exts { // subtitle file without language tag = the user wants it
			if x.l == "" && !x.forced {
				return &subChoice{kind: "file", file: x.p}
			}
		}
	}
	// forced subtitles (foreign-language parts) in the audio language or a preferred language
	for _, lang := range append([]string{audioLang}, subPrefs...) {
		if lang == "" {
			continue
		}
		for _, x := range exts {
			if x.forced && x.l == lang {
				return &subChoice{kind: "file", file: x.p, lang: x.l}
			}
		}
		for _, t := range st {
			if asBool(t["forced"]) && asStr(t["lang"]) == lang {
				return emb(t)
			}
		}
	}
	return nil
}
