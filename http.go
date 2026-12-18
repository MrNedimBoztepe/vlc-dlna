package main

import (
	"crypto/subtle"
	"embed"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed web.html
var WEB_PAGE string

// the web interface's fonts, served locally so the page works offline and asks no third party
//
//go:embed fonts/*.woff2
var webFonts embed.FS

var (
	nptRe       = regexp.MustCompile(`npt=([\d:.]+)`)
	nonLetterRe = regexp.MustCompile(`[^a-z]`)
	streamURLRe = regexp.MustCompile(`^(https?|rtsp|mms)://`)
)

// hostAllowed blocks DNS rebinding: browsers send the attacker's domain as Host, devices use an IP.
func hostAllowed(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	return host == "" || strings.EqualFold(host, "localhost") || net.ParseIP(host) != nil
}

func parseNPT(v string) float64 {
	m := nptRe.FindStringSubmatch(v)
	if m == nil {
		return 0
	}
	secs := 0.0
	for _, p := range strings.Split(m[1], ":") {
		f, _ := strconv.ParseFloat(p, 64)
		secs = secs*60 + f
	}
	return secs
}

type Server struct {
	app      *App
	srv      *http.Server
	restart  bool
	seenMu   sync.Mutex
	seen     map[string]time.Time
	shutdown sync.Once
}

// req bundles one request with its response writer.
type req struct {
	s *Server
	w http.ResponseWriter
	r *http.Request
	q map[string]string
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := map[string]string{}
	for k, v := range r.URL.Query() {
		q[k] = v[0]
	}
	x := &req{s, w, r, q}
	w.Header().Set("Server", SERVER_HEADER)
	if !hostAllowed(r.Host) {
		x.text(403, "Forbidden host")
		return
	}
	x.logAccess()
	defer func() {
		if e := recover(); e != nil && e != http.ErrAbortHandler {
			logf("ERROR", "Error at %s: %v", r.URL.Path, e)
		}
	}()
	switch r.Method {
	case "GET", "HEAD":
		x.route(r.Method == "HEAD")
	case "POST":
		x.post()
	case "SUBSCRIBE":
		x.subscribe()
	case "UNSUBSCRIBE":
		s.app.events.Unsubscribe(r.Header.Get("SID"))
		x.send(200, "", "", nil, false)
	default:
		x.send(405, "Method not allowed", "", nil, false)
	}
}

// onlyIP keeps the rows whose field equals ip.
func onlyIP(rows []map[string]any, field, ip string) []map[string]any {
	out := []map[string]any{}
	for _, r := range rows {
		if asStr(r[field]) == ip {
			out = append(out, r)
		}
	}
	return out
}

func (x *req) ip() string {
	h, _, _ := net.SplitHostPort(x.r.RemoteAddr)
	return h
}

func (x *req) isLocal() bool { ip := x.ip(); return ip == "127.0.0.1" || ip == "::1" }

// lib is the library this client may see: with share_per_device a LAN device gets only its share.
// This computer (VLC, the web interface) always sees everything.
func (x *req) lib() *Library {
	app := x.s.app
	if x.isLocal() || x.ip() == app.ip || !app.cfg.Bool("share_per_device") {
		return app.lib
	}
	return app.deviceLib(x.ip())
}

// logAccess: first request of a LAN device per hour shows up in the log (helps with troubleshooting).
func (x *req) logAccess() {
	ip := x.ip()
	if x.isLocal() || ip == x.s.app.ip {
		return
	}
	x.s.seenMu.Lock()
	last := x.s.seen[ip]
	if time.Since(last) > time.Hour {
		x.s.seen[ip] = time.Now()
	}
	x.s.seenMu.Unlock()
	if time.Since(last) > time.Hour {
		ua := x.r.UserAgent()
		if len(ua) > 80 {
			ua = ua[:80]
		}
		logf("INFO", "Access from %s: \"%s %s\" (%s)", ip, x.r.Method, x.r.URL.Path, ua)
	}
}

func (x *req) base() string {
	host := x.s.app.ip
	if la, ok := x.r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok {
		if h, _, err := net.SplitHostPort(la.String()); err == nil {
			host = h
		}
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return fmt.Sprintf("http://%s:%d", host, x.s.app.port)
}

func (x *req) renderer() *Renderer {
	return x.s.app.renderers.Detect(x.ip(), x.r.Header.Get)
}

func (x *req) send(code int, body, ctype string, headers map[string]string, head bool) {
	if ctype == "" {
		ctype = "text/plain; charset=utf-8"
	}
	h := x.w.Header()
	h.Set("Content-Type", ctype)
	h.Set("Content-Length", strconv.Itoa(len(body)))
	for k, v := range headers {
		h[k] = []string{v} // keep DLNA header spelling
	}
	x.w.WriteHeader(code)
	if !head {
		io.WriteString(x.w, body)
	}
}

func (x *req) text(code int, body string) { x.send(code, body, "", nil, false) }

func (x *req) json(v any, code int) {
	b, _ := json.Marshal(v)
	x.send(code, string(b), "application/json; charset=utf-8", map[string]string{"Cache-Control": "no-store"}, false)
}

// ---- Routing ----

func (x *req) route(head bool) {
	p, app := x.r.URL.Path, x.s.app
	switch {
	case p == "/description.xml":
		x.renderer()
		x.send(200, app.Description(), `text/xml; charset="utf-8"`, nil, head)
	case p == "/cds.xml" || p == "/cms.xml" || p == "/mrr.xml":
		x.send(200, app.scpd[p[1:4]], `text/xml; charset="utf-8"`, nil, head)
	case strings.HasPrefix(p, "/font/"):
		b, err := webFonts.ReadFile("fonts/" + filepath.Base(p))
		if err != nil {
			x.send(404, "Not found", "", nil, head)
			return
		}
		x.send(200, string(b), "font/woff2", map[string]string{"Cache-Control": "max-age=604800"}, head)
	case strings.HasPrefix(p, "/icon/"):
		size := 48
		if strings.Contains(p, "120") {
			size = 120
		}
		x.send(200, string(app.icons[size]), "image/png", nil, head)
	case strings.HasPrefix(p, "/media/"):
		x.serveMedia(head)
	case strings.HasPrefix(p, "/transcode/"):
		x.serveTranscode(head)
	case strings.HasPrefix(p, "/thumb/"):
		x.serveThumb(head)
	case strings.HasPrefix(p, "/sub/"):
		x.serveSub(head)
	case p == "/" || p == "/web":
		if !(x.isLocal() || app.cfg.Bool("web_lan_access")) {
			x.text(403, "Web interface is only available locally")
			return
		}
		local := "false"
		if x.isLocal() {
			local = "true"
		}
		page := strings.ReplaceAll(strings.ReplaceAll(WEB_PAGE, "__TOKEN__", app.token), "__LOCAL__", local)
		x.send(200, page, "text/html; charset=utf-8", map[string]string{"Cache-Control": "no-store"}, head)
	case strings.HasPrefix(p, "/api/"):
		x.api(p[5:])
	case strings.HasPrefix(p, "/vlc/"):
		x.vlcAction(p[5:], head)
	default:
		x.send(404, "Not found", "", nil, head)
	}
}

// ---- Actions from the VLC sidebar ----
// VLC "plays" these addresses; the server runs the action and returns an empty playlist so VLC
// shows no error.
func (x *req) vlcAction(name string, head bool) {
	const empty, emptyType = "#EXTM3U\n", "audio/x-mpegurl"
	if !x.isLocal() {
		x.send(403, "Local only", "", nil, head)
		return
	}
	if head {
		x.send(200, empty, emptyType, nil, true)
		return
	}
	switch {
	case name == "open":
		page := nonLetterRe.ReplaceAllString(x.q["page"], "")
		if page == "" {
			page = "status"
		}
		go openBrowser(fmt.Sprintf("http://127.0.0.1:%d/web#%s", x.s.app.port, page))
		x.send(200, empty, emptyType, nil, false)
	case name == "restart" && x.authorized():
		x.send(200, empty, emptyType, nil, false)
		x.s.Shutdown(true)
	default:
		x.send(404, "", "", nil, false)
	}
}

func openBrowser(u string) {
	switch runtime.GOOS {
	case "darwin":
		exec.Command("open", u).Run()
	case "windows":
		command("rundll32", "url.dll,FileProtocolHandler", u).Run()
	default:
		exec.Command("xdg-open", u).Run()
	}
}

// ---- API ----

func (x *req) authorized() bool {
	tok := x.r.Header.Get("X-Token")
	if tok == "" {
		tok = x.q["token"]
	}
	return subtle.ConstantTimeCompare([]byte(tok), []byte(x.s.app.token)) == 1
}

func (x *req) mediaURL(e *Entry) string {
	if e.URL != "" {
		return e.URL
	}
	name := "x"
	if e.Path != "" {
		name = filepath.Base(e.Path)
	}
	return x.base() + "/media/" + qid(e.ID) + "/" + url.PathEscape(name)
}

func (x *req) api(name string) {
	app, q := x.s.app, x.q
	cfg := app.cfg
	if name == "ping" {
		x.text(200, fmt.Sprintf("OK %s http://%s:%d/web", cfg.Str("name"), app.ip, app.port))
		return
	}
	if !(x.isLocal() || cfg.Bool("web_lan_access")) {
		x.text(403, "Forbidden")
		return
	}
	switch name {
	case "status":
		var shares []map[string]any
		lib := x.lib()
		for _, s := range lib.Shares() {
			errMsg := ""
			if s.Exists && lib.Scan(s.Path) == nil {
				if v, ok := lib.ScanErrors.Load(s.Path); ok {
					errMsg = v.(string)
				}
			}
			shares = append(shares, map[string]any{"path": s.Path, "name": s.Name, "key": s.Key, "exists": s.Exists, "error": errMsg})
		}
		if shares == nil {
			shares = []map[string]any{}
		}
		renderers, streams := app.renderers.Snapshot(), app.streams.Snapshot()
		if lib != app.lib { // a device restricted to one share sees only itself
			renderers, streams = onlyIP(renderers, "ip", x.ip()), onlyIP(streams, "client", x.ip())
		}
		devShares := cfg.Map("device_shares")
		for _, r := range renderers {
			if x.isLocal() {
				mac := macFor(asStr(r["ip"]))
				r["mac"], r["share"] = mac, devShares[mac]
			}
		}
		x.json(map[string]any{"name": cfg.Str("name"), "version": VERSION, "ip": app.ip, "port": app.port,
			"uptime": int(time.Since(app.started).Seconds()), "shares": shares,
			"renderers": renderers, "streams": streams,
			"share_per_device": cfg.Bool("share_per_device"), "default_share": devShares["default"],
			"allow_delete": cfg.Bool("allow_delete"), "delete_mode": cfg.Str("delete_mode"),
			"update_id": app.lib.UpdateID(), "vlc": findVLC(cfg)}, 200)
		return
	case "browse":
		oid := q["id"]
		if oid == "" {
			oid = "0"
		}
		obj := x.lib().Get(oid)
		if obj == nil {
			x.json(map[string]any{"error": "Not found"}, 404)
			return
		}
		out := []map[string]any{}
		if obj.Container {
			for _, e := range x.lib().Children(oid) {
				d := map[string]any{"id": e.ID, "title": e.Title, "container": e.Container}
				if e.Container {
					d["count"] = e.Count
				} else {
					var dur any
					if v := e.Meta.F("duration"); v > 0 {
						dur = v
					}
					var variant any
					if e.Variant != "" {
						variant = e.Variant
					}
					var watch any
					if e.Watch != "" {
						watch = e.Watch
					}
					d["kind"], d["size"], d["deletable"], d["variant"] = e.Kind, e.Size, e.Deletable, variant
					d["watch"], d["progress"], d["duration"], d["info"] = watch, e.Progress, dur, metaSummary(e.Meta)
					d["url"] = x.mediaURL(e)
				}
				out = append(out, d)
			}
		}
		x.json(map[string]any{"id": oid, "title": obj.Title, "parent": obj.Parent, "items": out}, 200)
		return
	case "browse.txt":
		if !x.isLocal() { // only for VLC on this computer: contains local paths
			x.text(403, "Forbidden")
			return
		}
		// Folder browser of the VLC extension. Header: id, title, parent id;
		// then per entry: D|F, id, label, local path, URL, start second
		oid := q["id"]
		if oid == "" {
			oid = "0"
		}
		obj := app.lib.Get(oid)
		if obj == nil {
			x.text(404, "ERROR Not found")
			return
		}
		row := func(f ...string) string {
			for i := range f {
				f[i] = oneLine(f[i])
			}
			return strings.Join(f, "\t")
		}
		out := []string{row(oid, obj.Title, obj.Parent)}
		if obj.Container {
			for _, e := range app.lib.Children(oid) {
				if e.Container {
					out = append(out, row("D", e.ID, fmt.Sprintf("📁  %s  (%d)", e.Title, e.Count), "", "", ""))
					continue
				}
				var bits []string
				if e.Meta.F("duration") > 0 {
					bits = append(bits, strings.Split(metaSummary(e.Meta), " · ")[0])
				}
				if e.Size >= 1e9 {
					bits = append(bits, fmt.Sprintf("%.1f GB", float64(e.Size)/1e9))
				} else if e.Size > 0 {
					bits = append(bits, fmt.Sprintf("%d MB", e.Size/1e6))
				}
				mark := ""
				if e.Watch == "started" {
					mark = "◐ "
				}
				start := ""
				if strings.HasPrefix(e.Variant, "resume:") {
					start = e.Variant[7:]
					mark = ""
				}
				// play conversion variants only through the server, otherwise the file itself
				path := ""
				if e.Variant == "" || start != "" {
					path = e.Path
				}
				if strings.ContainsAny(path, "\t\n") {
					path = "" // path does not fit the line format -> VLC uses the URL
				}
				label := mark + e.Title
				if len(bits) > 0 {
					label += "   [" + strings.Join(bits, " · ") + "]"
				}
				out = append(out, row("F", e.ID, label, path, x.mediaURL(e), start))
			}
		}
		x.text(200, strings.Join(out, "\n"))
		return
	case "shares.txt":
		var ps []string
		for _, s := range app.lib.Shares() {
			ps = append(ps, s.Path)
		}
		x.text(200, strings.Join(ps, "\n"))
		return
	// ---- text formats for the VLC extension (Lua has no JSON parser) ----
	case "config.txt":
		var lines []string
		for _, k := range SETTING_ORDER {
			v := SettingGet(cfg, k)
			if SETTINGS[k].typ == "bool" {
				v = map[bool]string{true: "1", false: "0"}[asBool(v)]
			}
			lines = append(lines, k+"="+asStr(v))
		}
		as := "0"
		if autostartEnabled() {
			as = "1"
		}
		lines = append(lines, "autostart="+as, fmt.Sprintf("running_port=%d", app.port), "vlc_found="+findVLC(cfg))
		x.text(200, strings.Join(lines, "\n"))
		return
	case "config.json":
		var items []map[string]any
		for _, k := range SETTING_ORDER {
			s := SETTINGS[k]
			lb, ok := SETTING_LABELS[k]
			if !ok {
				lb = [3]string{"More", k, ""}
			}
			d := map[string]any{"key": k, "type": s.typ, "value": SettingGet(cfg, k), "section": lb[0],
				"label": lb[1], "hint": lb[2], "restart": s.restart}
			if s.typ == "int" {
				lo, _ := strconv.Atoi(s.lim[0])
				hi, _ := strconv.Atoi(s.lim[1])
				d["min"], d["max"] = lo, hi
			}
			if s.typ == "choice" {
				d["choices"] = s.lim
			}
			items = append(items, d)
		}
		var profiles []string
		for _, r := range app.renderers.profiles {
			profiles = append(profiles, r.Name)
		}
		ws := cfg.List("web_streams")
		if ws == nil {
			ws = []any{}
		}
		x.json(map[string]any{"settings": items, "autostart": autostartEnabled(), "profiles": profiles,
			"web_streams": ws, "vlc_found": findVLC(cfg), "meta": app.MetaStatus()}, 200)
		return
	case "tree.txt":
		if !x.isLocal() { // only for VLC on this computer: contains local paths
			x.text(403, "Forbidden")
			return
		}
		x.text(200, app.LibraryTree())
		return
	case "tree.ver":
		x.text(200, app.TreeVersion())
		return
	case "meta.txt":
		ms := app.MetaStatus()
		var lines []string
		for _, k := range []string{"source", "engine", "ffmpeg", "ffprobe", "mediainfo", "spotlight", "indexed",
			"pending", "failed", "by_source", "videos", "movies", "series", "photos", "music", "watched"} {
			lines = append(lines, k+"="+fmt.Sprint(ms[k]))
		}
		x.text(200, strings.Join(lines, "\n"))
		return
	case "devices.txt":
		var lines []string
		for _, d := range app.renderers.Snapshot() {
			f := "0"
			if d["forced"].(bool) {
				f = "1"
			}
			lines = append(lines, fmt.Sprintf("%s\t%s\t%s\t%s", d["ip"], d["name"], f, oneLine(asStr(d["ua"]))))
		}
		x.text(200, strings.Join(lines, "\n"))
		return
	case "profiles.txt":
		var lines []string
		for _, r := range app.renderers.profiles {
			lines = append(lines, r.Name)
		}
		x.text(200, strings.Join(lines, "\n"))
		return
	case "webstreams.txt":
		var lines []string
		for _, s := range cfg.List("web_streams") {
			m, _ := s.(map[string]any)
			lines = append(lines, firstNonEmpty(asStr(m["title"]), asStr(m["url"]))+"\t"+asStr(m["url"]))
		}
		x.text(200, strings.Join(lines, "\n"))
		return
	case "streams.txt":
		var lines []string
		for _, s := range app.streams.Snapshot() {
			lines = append(lines, fmt.Sprintf("%s\t%s\t%s\t%s\t%s\t%d", s["id"], s["title"], s["renderer"], s["client"], s["mode"], s["bytes"].(int64)>>20))
		}
		x.text(200, strings.Join(lines, "\n"))
		return
	}
	// ---- from here on: writing actions, token required ----
	if !x.authorized() {
		x.text(403, "Token missing or wrong")
		return
	}
	switch name {
	case "delete":
		var ok bool
		var msg string
		if id, has := q["id"]; has {
			ok, msg = app.Delete(x.lib(), id, "")
		} else {
			ok, msg = app.Delete(x.lib(), "", q["path"])
		}
		if ok {
			x.text(200, "OK "+msg)
		} else {
			x.text(400, "ERROR "+msg)
		}
		return
	case "watch":
		e := x.lib().Get(q["id"])
		if e == nil || e.Container || e.Path == "" {
			x.text(404, "ERROR unknown")
			return
		}
		app.watch.Set(e.Path, q["played"] == "1")
		app.Changed("0", "MLv")
		x.text(200, "OK")
		return
	case "meta/rescan":
		app.meta.Rescan(q["force"] == "1")
		app.bump()
		x.text(200, "OK")
		return
	case "stream/stop":
		if app.streams.Stop(q["id"]) {
			x.text(200, "OK")
		} else {
			x.text(200, "ERROR unknown")
		}
		return
	case "reload":
		cfg.load()
		app.Changed("0", "P")
		x.text(200, "OK")
		return
	}
	if !x.isLocal() {
		x.text(403, "Only allowed locally")
		return
	}
	switch name {
	case "share/add", "share/remove":
		path := realPath(expandUser(q["path"]))
		shares := cfg.List("shares")
		var keep []any
		found := false
		for _, s := range shares {
			sp := ""
			switch v := s.(type) {
			case string:
				sp = v
			case map[string]any:
				sp = asStr(v["path"])
			}
			cur := realPath(expandUser(sp))
			found = found || cur == path
			if name == "share/add" || cur != path {
				keep = append(keep, s)
			}
		}
		if name == "share/add" {
			if !isDir(path) {
				x.text(400, "ERROR Folder does not exist: "+path)
				return
			}
			if !found {
				keep = append(keep, path)
			}
		}
		if keep == nil {
			keep = []any{}
		}
		cfg.Set("shares", keep)
		app.Changed("0")
		x.text(200, "OK")
	case "config/set":
		var msgs []string
		restart, okAll := false, true
		for k, v := range q {
			if k == "token" {
				continue
			}
			ok, m, r := SettingSet(cfg, k, v)
			okAll = okAll && ok
			restart = restart || r
			if !ok {
				msgs = append(msgs, m)
			}
		}
		app.Changed("0")
		switch {
		case !okAll:
			x.text(400, "ERROR "+strings.Join(msgs, "; "))
		case restart:
			x.text(200, "OK RESTART")
		default:
			x.text(200, "OK")
		}
	case "device/profile":
		ip, prof := q["ip"], q["profile"]
		if net.ParseIP(ip).To4() == nil {
			x.text(400, "ERROR invalid IP")
			return
		}
		if prof != "" && app.renderers.Profile(prof) == nil {
			x.text(400, "ERROR unknown profile")
			return
		}
		app.renderers.SetOverride(ip, prof)
		x.text(200, "OK")
	case "device/share": // ip "default" sets the share for devices without their own
		ip, share := q["ip"], q["share"]
		key := "default"
		if ip != "default" {
			if key = macFor(ip); key == "" {
				x.text(400, "ERROR MAC address of this device is unknown")
				return
			}
		}
		if share != "" && !slices.ContainsFunc(app.lib.Shares(), func(s Share) bool { return s.Path == share }) {
			x.text(400, "ERROR unknown share")
			return
		}
		m := map[string]any{} // a copy: the stored map must not change outside Set
		for k, v := range cfg.Map("device_shares") {
			m[k] = v
		}
		if share == "" && key != "default" {
			delete(m, key)
		} else {
			m[key] = share
		}
		cfg.Set("device_shares", m)
		app.Changed()
		x.text(200, "OK")
	case "webstream/add", "webstream/remove":
		u := strings.TrimSpace(q["url"])
		streams := []any{}
		for _, s := range cfg.List("web_streams") {
			m, _ := s.(map[string]any)
			if name == "webstream/add" || asStr(m["url"]) != u {
				streams = append(streams, s)
			}
		}
		if name == "webstream/add" {
			if !streamURLRe.MatchString(u) {
				x.text(400, "ERROR URL must start with http://, https://, rtsp:// or mms://")
				return
			}
			streams = append(streams, map[string]any{"title": firstNonEmpty(strings.TrimSpace(q["title"]), u), "url": u})
		}
		cfg.Set("web_streams", streams)
		app.Changed("0", "W")
		x.text(200, "OK")
	case "autostart":
		if err := autostartSet(q["enable"] == "1"); err != nil {
			x.text(500, "ERROR "+err.Error())
			return
		}
		x.text(200, "OK")
	case "shutdown", "restart":
		x.text(200, "OK")
		x.s.Shutdown(name == "restart")
	default:
		x.text(404, "Unknown API")
	}
}

// ---- SOAP ----

type soapResult [][2]string

type soapFault struct {
	code int
	desc string
}

func (x *req) post() {
	p := x.r.URL.Path
	if strings.HasPrefix(p, "/api/") {
		x.api(p[5:])
		return
	}
	if !strings.HasPrefix(p, "/ctl/") {
		x.text(404, "Not found")
		return
	}
	svc := p[5:]
	ns := map[string]string{"cds": CDS, "cms": CMS, "mrr": MRR}[svc]
	body, _ := io.ReadAll(io.LimitReader(x.r.Body, 1<<20))
	r := x.renderer()
	action, args, err := parseSOAP(body)
	if err != nil || ns == "" {
		x.soapFault(401, "Invalid Action")
		return
	}
	logf("DEBUG", "SOAP %s.%s %v", svc, action, args)
	res, fault := x.soap(svc, action, args, r)
	if fault != nil {
		x.soapFault(fault.code, fault.desc)
		return
	}
	var inner strings.Builder
	for _, kv := range res {
		fmt.Fprintf(&inner, "<%s>%s</%s>", kv[0], xesc(kv[1]), kv[0])
	}
	out := `<?xml version="1.0" encoding="utf-8"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" ` +
		`s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body>` +
		fmt.Sprintf(`<u:%sResponse xmlns:u="%s">%s</u:%sResponse></s:Body></s:Envelope>`, action, ns, inner.String(), action)
	x.send(200, out, `text/xml; charset="utf-8"`, map[string]string{"EXT": ""}, false)
}

func parseSOAP(body []byte) (string, map[string]string, error) {
	d := xml.NewDecoder(strings.NewReader(string(body)))
	depth, bodyDepth := 0, -1
	action, cur := "", ""
	args := map[string]string{}
	for {
		tok, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			switch {
			case bodyDepth < 0 && t.Name.Local == "Body":
				bodyDepth = depth
			case bodyDepth > 0 && depth == bodyDepth+1 && action == "":
				action = t.Name.Local
			case action != "" && depth == bodyDepth+2:
				cur = t.Name.Local
				args[cur] = ""
			}
		case xml.CharData:
			if cur != "" {
				args[cur] += string(t)
			}
		case xml.EndElement:
			if depth == bodyDepth+2 {
				cur = ""
			}
			depth--
		}
	}
	if action == "" {
		return "", nil, fmt.Errorf("no SOAP body")
	}
	return action, args, nil
}

func (x *req) soapFault(code int, desc string) {
	out := `<?xml version="1.0" encoding="utf-8"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" ` +
		`s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body><s:Fault>` +
		"<faultcode>s:Client</faultcode><faultstring>UPnPError</faultstring><detail>" +
		fmt.Sprintf(`<UPnPError xmlns="urn:schemas-upnp-org:control-1-0"><errorCode>%d</errorCode>`, code) +
		"<errorDescription>" + xesc(desc) + "</errorDescription></UPnPError></detail></s:Fault></s:Body></s:Envelope>"
	x.send(500, out, `text/xml; charset="utf-8"`, nil, false)
}

func page[T any](items []T, args map[string]string) ([]T, int) {
	start, _ := strconv.Atoi(args["StartingIndex"])
	count, _ := strconv.Atoi(args["RequestedCount"])
	if start < 0 || start > len(items) {
		start = len(items)
	}
	end := len(items)
	if count > 0 && start+count < end {
		end = start + count
	}
	return items[start:end], len(items)
}

func (x *req) soap(svc, action string, args map[string]string, r *Renderer) (soapResult, *soapFault) {
	app := x.s.app
	uid := strconv.FormatInt(app.lib.UpdateID(), 10)
	browseResult := func(items []*Entry, total int) soapResult {
		return soapResult{{"Result", app.DIDL(items, x.base(), r)}, {"NumberReturned", strconv.Itoa(len(items))},
			{"TotalMatches", strconv.Itoa(total)}, {"UpdateID", uid}}
	}
	switch svc + "." + action {
	case "cds.Browse":
		oid := args["ObjectID"]
		if oid == "" {
			oid = "0"
		}
		obj := x.lib().Get(oid)
		if args["BrowseFlag"] == "BrowseMetadata" {
			if obj == nil {
				return nil, &soapFault{701, "No such object"}
			}
			return browseResult([]*Entry{obj}, 1), nil
		}
		if obj == nil || !obj.Container {
			return nil, &soapFault{701, "No such object"}
		}
		items, total := page(x.lib().Children(oid), args)
		return browseResult(items, total), nil
	case "cds.Search":
		crit := args["SearchCriteria"]
		if crit == "" {
			crit = "*"
		}
		items, total := page(x.lib().Search(crit, 500), args)
		return browseResult(items, total), nil
	case "cds.DestroyObject":
		if !(app.cfg.Bool("allow_delete") && app.cfg.Bool("delete_via_upnp")) {
			return nil, &soapFault{711, "Restricted object"}
		}
		ok, msg := app.Delete(x.lib(), args["ObjectID"], "")
		logf("INFO", "DestroyObject from %s (%s): %s", x.ip(), r.Name, msg)
		if !ok {
			code := 711
			if strings.Contains(strings.ToLower(msg), "not found") {
				code = 701
			}
			return nil, &soapFault{code, msg}
		}
		return soapResult{}, nil
	case "cds.GetSearchCapabilities":
		return soapResult{{"SearchCaps", "dc:title,upnp:class,upnp:artist,upnp:album,upnp:genre"}}, nil
	case "cds.GetSortCapabilities":
		return soapResult{{"SortCaps", "dc:title"}}, nil
	case "cds.GetSystemUpdateID":
		return soapResult{{"Id", uid}}, nil
	case "cds.X_GetFeatureList":
		return soapResult{{"FeatureList", `<?xml version="1.0" encoding="UTF-8"?><Features xmlns="urn:schemas-upnp-org:av:avs" ` +
			`xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xsi:schemaLocation="urn:schemas-upnp-org:av:avs ` +
			`http://www.upnp.org/schemas/av/avs.xsd"><Feature name="samsung.com_BASICVIEW" version="1">` +
			`<container id="0" type="object.item.audioItem"/><container id="0" type="object.item.videoItem"/>` +
			`<container id="0" type="object.item.imageItem"/></Feature></Features>`}}, nil
	case "cms.GetProtocolInfo":
		return soapResult{{"Source", app.SourceProtocols()}, {"Sink", ""}}, nil
	case "cms.GetCurrentConnectionIDs":
		return soapResult{{"ConnectionIDs", "0"}}, nil
	case "cms.GetCurrentConnectionInfo":
		return soapResult{{"RcsID", "-1"}, {"AVTransportID", "-1"}, {"ProtocolInfo", ""}, {"PeerConnectionManager", ""},
			{"PeerConnectionID", "-1"}, {"Direction", "Output"}, {"Status", "OK"}}, nil
	case "mrr.IsAuthorized", "mrr.IsValidated":
		return soapResult{{"Result", "1"}}, nil
	case "mrr.RegisterDevice":
		return soapResult{{"RegistrationRespMsg", ""}}, nil
	}
	return nil, &soapFault{401, "Invalid Action"}
}

// ---- GENA ----

var timeoutRe = regexp.MustCompile(`(\d+)`)

func (x *req) subscribe() {
	app := x.s.app
	svc := x.r.URL.Path[strings.LastIndex(x.r.URL.Path, "/")+1:]
	timeout := 1800
	if m := timeoutRe.FindStringSubmatch(x.r.Header.Get("TIMEOUT")); m != nil {
		timeout, _ = strconv.Atoi(m[1])
		timeout = min(timeout, 3600)
	}
	sid := x.r.Header.Get("SID")
	if sid != "" {
		if !app.events.Renew(sid, time.Duration(timeout)*time.Second) {
			x.send(412, "", "", nil, false)
			return
		}
	} else {
		initial := map[string][]prop{
			"cds": {{"SystemUpdateID", strconv.FormatInt(app.lib.UpdateID(), 10)}, {"ContainerUpdateIDs", ""}, {"TransferIDs", ""}},
			"cms": {{"SourceProtocolInfo", app.SourceProtocols()}, {"SinkProtocolInfo", ""}, {"CurrentConnectionIDs", "0"}},
			"mrr": {{"AuthorizationGrantedUpdateID", "1"}, {"AuthorizationDeniedUpdateID", "1"},
				{"ValidationSucceededUpdateID", "1"}, {"ValidationRevokedUpdateID", "1"}},
		}[svc]
		sid = app.events.Subscribe(svc, x.r.Header.Get("CALLBACK"), time.Duration(timeout)*time.Second, initial)
	}
	x.send(200, "", "", map[string]string{"SID": sid, "TIMEOUT": fmt.Sprintf("Second-%d", timeout)}, false)
}

// ---- Media delivery ----

func (x *req) itemFromPath(prefix string) *Entry {
	rest := strings.TrimPrefix(x.r.URL.EscapedPath(), prefix)
	seg := strings.SplitN(rest, "/", 2)[0]
	if prefix == "/thumb/" {
		if i := strings.LastIndex(seg, "."); i >= 0 {
			seg = seg[:i]
		}
	}
	oid, err := url.PathUnescape(seg)
	if err != nil {
		return nil
	}
	return x.lib().Get(oid)
}

func (x *req) dlnaHeaders(e *Entry, transcoded bool) map[string]string {
	pn := ""
	if !transcoded {
		pn = DLNA_PN[extOf(e.Path)]
	} else if e.Kind == "audio" {
		pn = "MP3"
	}
	mode := "Streaming"
	if e.Kind == "image" {
		mode = "Interactive"
	}
	h := map[string]string{"transferMode.dlna.org": mode, "contentFeatures.dlna.org": dlnaFeatures(e.Kind, pn, transcoded)}
	if len(e.Subs) > 0 && !transcoded {
		h["CaptionInfo.sec"] = fmt.Sprintf("%s/sub/%s/0.%s", x.base(), qid(e.ID), extOf(e.Subs[0]))
	}
	return h
}

var rangeRe = regexp.MustCompile(`^bytes=(\d*)-(\d*)`)

func (x *req) serveMedia(head bool) {
	e := x.itemFromPath("/media/")
	if e == nil || e.Container || e.Path == "" || !isFile(e.Path) {
		x.send(404, "Not found", "", nil, head)
		return
	}
	r := x.renderer()
	f, err := os.Open(e.Path)
	if err != nil {
		x.send(404, "Not found", "", nil, head)
		return
	}
	defer f.Close()
	fi, _ := f.Stat()
	size := fi.Size()
	start, end, status := int64(0), size-1, 200
	if m := rangeRe.FindStringSubmatch(strings.TrimSpace(x.r.Header.Get("Range"))); m != nil {
		if m[1] != "" {
			start, _ = strconv.ParseInt(m[1], 10, 64)
			if m[2] != "" {
				v, _ := strconv.ParseInt(m[2], 10, 64)
				end = min(v, size-1)
			}
		} else if m[2] != "" {
			v, _ := strconv.ParseInt(m[2], 10, 64)
			start = max(0, size-v)
		}
		if start >= size || end < start {
			x.send(416, "", "", map[string]string{"Content-Range": fmt.Sprintf("bytes */%d", size)}, head)
			return
		}
		status = 206
	}
	length := end - start + 1
	mime := r.Mime(extOf(e.Path))
	if mime == "" {
		mime = mimeOf(e.Path)
	}
	h := x.w.Header()
	h.Set("Content-Type", mime)
	h.Set("Content-Length", strconv.FormatInt(length, 10))
	h.Set("Accept-Ranges", "bytes")
	if status == 206 {
		h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
	}
	for k, v := range x.dlnaHeaders(e, false) {
		h[k] = []string{v}
	}
	x.w.WriteHeader(status)
	if head || length <= 0 {
		return
	}
	st := x.s.app.streams.Add(&Stream{Path: e.Path, Title: e.Title, Client: x.ip(), Renderer: r.Name, Mode: "direct", abort: x.abortWrite})
	defer func() {
		x.s.app.streams.Remove(st.ID)
		// progress = highest delivered byte position (TVs seek via Range); short reads (index at the
		// end of the file, previews, pre-buffering) do not count as watching
		openEnded := end == size-1
		enough := float64(st.Bytes.Load()) >= max(8*1024*1024, float64(size)*0.02) || (size < 16*1024*1024 && start == 0)
		if (e.Kind == "video" || e.Kind == "audio") && size > 0 && openEnded && enough && time.Since(st.Started) >= 5*time.Second {
			x.s.app.watch.Record(e.Path, float64(start+st.Bytes.Load())/float64(size))
		}
	}()
	rf, _ := x.w.(io.ReaderFrom) // uses sendfile (zero copy) for *os.File sources
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return
	}
	remaining := length
	for remaining > 0 && !st.Cancelled() {
		n := min(remaining, 4*1024*1024)
		var sent int64
		var err error
		if rf != nil {
			sent, err = rf.ReadFrom(io.LimitReader(f, n))
		} else {
			sent, err = io.CopyN(x.w, f, n)
		}
		remaining -= sent
		st.Bytes.Add(sent)
		if err != nil || sent == 0 {
			break
		}
	}
}

// abortWrite makes a blocked write to the client fail at once, which closes the connection.
func (x *req) abortWrite() { http.NewResponseController(x.w).SetWriteDeadline(time.Now()) }

func (x *req) serveTranscode(head bool) {
	e := x.itemFromPath("/transcode/")
	if e == nil || e.Container || e.Path == "" || !isFile(e.Path) {
		x.send(404, "Not found", "", nil, head)
		return
	}
	app, r := x.s.app, x.renderer()
	mime := "audio/mpeg"
	if e.Kind == "video" {
		mime = "video/mpeg"
	}
	tsr := x.r.Header.Get("TimeSeekRange.dlna.org")
	start := 0.0
	if tsr != "" {
		start = parseNPT(tsr)
	}
	fullDur := e.Meta.F("duration")
	plan := app.PlanStream(e, r)
	dur := 0.0
	if fullDur > 0 {
		dur = max(0, fullDur-plan.offset)
	}
	h := x.w.Header()
	h.Set("Content-Type", mime)
	h.Set("Connection", "close")
	h["realTimeInfo.dlna.org"] = []string{"DLNA.ORG_TLAG=*"}
	if tsr != "" {
		if dur > 0 {
			h["TimeSeekRange.dlna.org"] = []string{fmt.Sprintf("npt=%.3f-%.3f/%.3f", start, dur, dur)}
		} else {
			h["TimeSeekRange.dlna.org"] = []string{fmt.Sprintf("npt=%.3f-", start)}
		}
	}
	for k, v := range x.dlnaHeaders(e, true) {
		h[k] = []string{v}
	}
	x.w.WriteHeader(200)
	if head {
		return
	}
	args := app.TranscodeArgs(e.Path, e.Kind, plan, start, e.Meta, r)
	if args == nil {
		logf("ERROR", "Neither ffmpeg nor VLC found - transcoding impossible")
		return
	}
	// one transcoding process per device (TVs open new connections when seeking)
	app.streams.StopTranscodesFor(x.ip())
	st := app.streams.Add(&Stream{Path: e.Path, Title: e.Title, Client: x.ip(), Renderer: r.Name, Mode: "transcoded", abort: x.abortWrite})
	what := "Transcoding"
	if plan.copyVideo {
		what = "Copying video, converting audio"
	}
	why := ""
	if len(plan.why) > 0 {
		why = " [" + strings.Join(plan.why, ", ") + "]"
	}
	logf("INFO", "%s (%s) for %s (%s): %s from %.0fs%s", what, filepath.Base(args[0]), x.ip(), r.Name, e.Title, plan.offset+start, why)
	logf("DEBUG", "Command: %s", strings.Join(args, " "))
	c := command(args...)
	out, err := c.StdoutPipe()
	if err != nil || c.Start() != nil {
		app.streams.Remove(st.ID)
		return
	}
	st.SetProc(c)
	defer func() {
		c.Process.Kill()
		c.Wait()
		app.streams.Remove(st.ID)
		if fullDur > 0 && e.Kind != "image" && time.Since(st.Started) >= 5*time.Second {
			app.watch.Record(e.Path, (plan.offset+start+time.Since(st.Started).Seconds())/fullDur)
		}
	}()
	fl, _ := x.w.(http.Flusher)
	buf := make([]byte, 256*1024)
	for !st.Cancelled() {
		n, err := out.Read(buf)
		if n > 0 {
			if _, werr := x.w.Write(buf[:n]); werr != nil {
				return
			}
			if fl != nil {
				fl.Flush()
			}
			st.Bytes.Add(int64(n))
		}
		if err != nil {
			return
		}
	}
}

func (x *req) serveThumb(head bool) {
	e := x.itemFromPath("/thumb/")
	if e == nil {
		x.send(404, "", "", nil, head)
		return
	}
	src, kind := e.Path, e.Kind
	if e.Container || e.Kind == "audio" {
		src, kind = e.Cover, "image"
	}
	f := ""
	if src != "" && isFile(src) {
		f = x.s.app.thumbs.Get(src, kind)
	}
	if f == "" {
		x.send(404, "", "", nil, head)
		return
	}
	data, err := os.ReadFile(f)
	if err != nil {
		x.send(404, "", "", nil, head)
		return
	}
	x.send(200, string(data), mimeOf(f), map[string]string{"Cache-Control": "max-age=86400",
		"contentFeatures.dlna.org": "DLNA.ORG_PN=JPEG_TN;DLNA.ORG_OP=01;DLNA.ORG_FLAGS=00900000000000000000000000000000",
		"transferMode.dlna.org":    "Interactive"}, head)
}

func (x *req) serveSub(head bool) {
	rest := strings.Split(strings.TrimPrefix(x.r.URL.EscapedPath(), "/sub/"), "/")
	if len(rest) != 2 {
		x.send(404, "", "", nil, head)
		return
	}
	oid, _ := url.PathUnescape(rest[0])
	e := x.lib().Get(oid)
	idx, err := strconv.Atoi(strings.SplitN(rest[1], ".", 2)[0])
	if e == nil || err != nil || idx < 0 || idx >= len(e.Subs) {
		x.send(404, "", "", nil, head)
		return
	}
	data, err := os.ReadFile(e.Subs[idx])
	if err != nil {
		x.send(404, "", "", nil, head)
		return
	}
	mt := SUBS[extOf(e.Subs[idx])]
	if mt == "" {
		mt = "text/plain"
	}
	x.send(200, string(data), mt, map[string]string{"transferMode.dlna.org": "Background"}, head)
}

// Shutdown stops SSDP and all streams, then the HTTP server; restart re-executes the program.
func (s *Server) Shutdown(restart bool) {
	s.shutdown.Do(func() {
		s.restart = restart
		go func() {
			time.Sleep(200 * time.Millisecond)
			s.app.ssdp.Stop()
			for _, st := range s.app.streams.Snapshot() {
				s.app.streams.Stop(st["id"].(string))
			}
			s.app.meta.flush()
			s.srv.Close()
		}()
	})
}
