package main

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"math/rand"
	"net"
	"net/http"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

// --------------------------------------------------------------------------- //
// UPnP descriptions
// --------------------------------------------------------------------------- //

const (
	CDS         = "urn:schemas-upnp-org:service:ContentDirectory:1"
	CMS         = "urn:schemas-upnp-org:service:ConnectionManager:1"
	MRR         = "urn:microsoft.com:service:X_MS_MediaReceiverRegistrar:1"
	DEVICE_TYPE = "urn:schemas-upnp-org:device:MediaServer:1"
)

type scpdArg struct{ name, dir, rel string }
type scpdAction struct {
	name string
	args []scpdArg
}
type scpdVar struct {
	name, typ string
	events    bool
	allowed   []string
}
type scpdSpec struct {
	actions []scpdAction
	vars    []scpdVar
}

func browseArgs(first, flagOrCrit, flagRel string) []scpdArg {
	return []scpdArg{{first, "in", "A_ARG_TYPE_ObjectID"}, {flagOrCrit, "in", flagRel},
		{"Filter", "in", "A_ARG_TYPE_Filter"}, {"StartingIndex", "in", "A_ARG_TYPE_Index"},
		{"RequestedCount", "in", "A_ARG_TYPE_Count"}, {"SortCriteria", "in", "A_ARG_TYPE_SortCriteria"},
		{"Result", "out", "A_ARG_TYPE_Result"}, {"NumberReturned", "out", "A_ARG_TYPE_Count"},
		{"TotalMatches", "out", "A_ARG_TYPE_Count"}, {"UpdateID", "out", "A_ARG_TYPE_UpdateID"}}
}

var SCPD = map[string]scpdSpec{
	"cds": {
		actions: []scpdAction{
			{"Browse", browseArgs("ObjectID", "BrowseFlag", "A_ARG_TYPE_BrowseFlag")},
			{"Search", browseArgs("ContainerID", "SearchCriteria", "A_ARG_TYPE_SearchCriteria")},
			{"DestroyObject", []scpdArg{{"ObjectID", "in", "A_ARG_TYPE_ObjectID"}}},
			{"GetSearchCapabilities", []scpdArg{{"SearchCaps", "out", "SearchCapabilities"}}},
			{"GetSortCapabilities", []scpdArg{{"SortCaps", "out", "SortCapabilities"}}},
			{"GetSystemUpdateID", []scpdArg{{"Id", "out", "SystemUpdateID"}}},
			{"X_GetFeatureList", []scpdArg{{"FeatureList", "out", "A_ARG_TYPE_Featurelist"}}},
		},
		vars: []scpdVar{
			{"A_ARG_TYPE_ObjectID", "string", false, nil}, {"A_ARG_TYPE_Result", "string", false, nil},
			{"A_ARG_TYPE_BrowseFlag", "string", false, []string{"BrowseMetadata", "BrowseDirectChildren"}},
			{"A_ARG_TYPE_Filter", "string", false, nil}, {"A_ARG_TYPE_SortCriteria", "string", false, nil},
			{"A_ARG_TYPE_SearchCriteria", "string", false, nil}, {"A_ARG_TYPE_Index", "ui4", false, nil},
			{"A_ARG_TYPE_Count", "ui4", false, nil}, {"A_ARG_TYPE_UpdateID", "ui4", false, nil},
			{"A_ARG_TYPE_Featurelist", "string", false, nil},
			{"SearchCapabilities", "string", false, nil}, {"SortCapabilities", "string", false, nil},
			{"SystemUpdateID", "ui4", true, nil}, {"ContainerUpdateIDs", "string", true, nil},
			{"TransferIDs", "string", true, nil},
		},
	},
	"cms": {
		actions: []scpdAction{
			{"GetProtocolInfo", []scpdArg{{"Source", "out", "SourceProtocolInfo"}, {"Sink", "out", "SinkProtocolInfo"}}},
			{"GetCurrentConnectionIDs", []scpdArg{{"ConnectionIDs", "out", "CurrentConnectionIDs"}}},
			{"GetCurrentConnectionInfo", []scpdArg{
				{"ConnectionID", "in", "A_ARG_TYPE_ConnectionID"}, {"RcsID", "out", "A_ARG_TYPE_RcsID"},
				{"AVTransportID", "out", "A_ARG_TYPE_AVTransportID"}, {"ProtocolInfo", "out", "A_ARG_TYPE_ProtocolInfo"},
				{"PeerConnectionManager", "out", "A_ARG_TYPE_ConnectionManager"},
				{"PeerConnectionID", "out", "A_ARG_TYPE_ConnectionID"}, {"Direction", "out", "A_ARG_TYPE_Direction"},
				{"Status", "out", "A_ARG_TYPE_ConnectionStatus"}}},
		},
		vars: []scpdVar{
			{"SourceProtocolInfo", "string", true, nil}, {"SinkProtocolInfo", "string", true, nil},
			{"CurrentConnectionIDs", "string", true, nil},
			{"A_ARG_TYPE_ConnectionStatus", "string", false, []string{"OK", "ContentFormatMismatch",
				"InsufficientBandwidth", "UnreliableChannel", "Unknown"}},
			{"A_ARG_TYPE_ConnectionManager", "string", false, nil},
			{"A_ARG_TYPE_Direction", "string", false, []string{"Input", "Output"}},
			{"A_ARG_TYPE_ProtocolInfo", "string", false, nil}, {"A_ARG_TYPE_ConnectionID", "i4", false, nil},
			{"A_ARG_TYPE_AVTransportID", "i4", false, nil}, {"A_ARG_TYPE_RcsID", "i4", false, nil},
		},
	},
	"mrr": {
		actions: []scpdAction{
			{"IsAuthorized", []scpdArg{{"DeviceID", "in", "A_ARG_TYPE_DeviceID"}, {"Result", "out", "A_ARG_TYPE_Result"}}},
			{"IsValidated", []scpdArg{{"DeviceID", "in", "A_ARG_TYPE_DeviceID"}, {"Result", "out", "A_ARG_TYPE_Result"}}},
			{"RegisterDevice", []scpdArg{{"RegistrationReqMsg", "in", "A_ARG_TYPE_RegistrationReqMsg"},
				{"RegistrationRespMsg", "out", "A_ARG_TYPE_RegistrationRespMsg"}}},
		},
		vars: []scpdVar{
			{"A_ARG_TYPE_DeviceID", "string", false, nil}, {"A_ARG_TYPE_Result", "int", false, nil},
			{"A_ARG_TYPE_RegistrationReqMsg", "bin.base64", false, nil},
			{"A_ARG_TYPE_RegistrationRespMsg", "bin.base64", false, nil},
			{"AuthorizationGrantedUpdateID", "ui4", true, nil}, {"AuthorizationDeniedUpdateID", "ui4", true, nil},
			{"ValidationSucceededUpdateID", "ui4", true, nil}, {"ValidationRevokedUpdateID", "ui4", true, nil},
		},
	},
}

func buildSCPD(spec scpdSpec) string {
	var a, v strings.Builder
	for _, act := range spec.actions {
		a.WriteString("<action><name>" + act.name + "</name><argumentList>")
		for _, x := range act.args {
			fmt.Fprintf(&a, "<argument><name>%s</name><direction>%s</direction><relatedStateVariable>%s</relatedStateVariable></argument>",
				x.name, x.dir, x.rel)
		}
		a.WriteString("</argumentList></action>")
	}
	for _, x := range spec.vars {
		al := ""
		if x.allowed != nil {
			al = "<allowedValueList>"
			for _, s := range x.allowed {
				al += "<allowedValue>" + s + "</allowedValue>"
			}
			al += "</allowedValueList>"
		}
		ev := "no"
		if x.events {
			ev = "yes"
		}
		fmt.Fprintf(&v, `<stateVariable sendEvents="%s"><name>%s</name><dataType>%s</dataType>%s</stateVariable>`, ev, x.name, x.typ, al)
	}
	return `<?xml version="1.0" encoding="utf-8"?><scpd xmlns="urn:schemas-upnp-org:service-1-0">` +
		"<specVersion><major>1</major><minor>0</minor></specVersion><actionList>" + a.String() +
		"</actionList><serviceStateTable>" + v.String() + "</serviceStateTable></scpd>"
}

// pngIcon draws an orange square with a white play triangle.
func pngIcon(size int) []byte {
	var raw bytes.Buffer
	for y := 0; y < size; y++ {
		raw.WriteByte(0)
		cy := (float64(y) + 0.5) / float64(size)
		for x := 0; x < size; x++ {
			cx := (float64(x) + 0.5) / float64(size)
			d := cy - 0.5
			if d < 0 {
				d = -d
			}
			if cx >= 0.36 && d <= 0.24*(0.72-cx)/0.36 {
				raw.Write([]byte{0xff, 0xff, 0xff, 0xff})
			} else {
				raw.Write([]byte{0xff, 0x88, 0x00, 0xff})
			}
		}
	}
	chunk := func(t string, d []byte) []byte {
		var b bytes.Buffer
		binary.Write(&b, binary.BigEndian, uint32(len(d)))
		b.WriteString(t)
		b.Write(d)
		binary.Write(&b, binary.BigEndian, crc32.ChecksumIEEE(append([]byte(t), d...)))
		return b.Bytes()
	}
	var ihdr bytes.Buffer
	binary.Write(&ihdr, binary.BigEndian, uint32(size))
	binary.Write(&ihdr, binary.BigEndian, uint32(size))
	ihdr.Write([]byte{8, 6, 0, 0, 0})
	var z bytes.Buffer
	w, _ := zlib.NewWriterLevel(&z, 9)
	w.Write(raw.Bytes())
	w.Close()
	var out bytes.Buffer
	out.WriteString("\x89PNG\r\n\x1a\n")
	out.Write(chunk("IHDR", ihdr.Bytes()))
	out.Write(chunk("IDAT", z.Bytes()))
	out.Write(chunk("IEND", nil))
	return out.Bytes()
}

var SERVER_HEADER = fmt.Sprintf("%s/1.0 UPnP/1.0 DLNADOC/1.50 VLC-DLNA/%s", strings.Title(runtime.GOOS), VERSION)

// --------------------------------------------------------------------------- //
// GENA events
// --------------------------------------------------------------------------- //

type subscription struct {
	svc     string
	urls    []string
	expires time.Time
	seq     int
}

type Events struct {
	mu   sync.Mutex
	subs map[string]*subscription
}

func NewEvents() *Events { return &Events{subs: map[string]*subscription{}} }

var cbRe = regexp.MustCompile(`<([^>]+)>`)

type prop struct{ k, v string }

func (ev *Events) Subscribe(svc, callback string, timeout time.Duration, initial []prop) string {
	var urls []string
	for _, m := range cbRe.FindAllStringSubmatch(callback, -1) {
		urls = append(urls, m[1])
	}
	sid := "uuid:" + newUUID()
	ev.mu.Lock()
	ev.subs[sid] = &subscription{svc: svc, urls: urls, expires: time.Now().Add(timeout)}
	ev.mu.Unlock()
	time.AfterFunc(500*time.Millisecond, func() { ev.send(sid, initial) })
	return sid
}

func (ev *Events) Renew(sid string, timeout time.Duration) bool {
	ev.mu.Lock()
	defer ev.mu.Unlock()
	if s := ev.subs[sid]; s != nil {
		s.expires = time.Now().Add(timeout)
		return true
	}
	return false
}

func (ev *Events) Unsubscribe(sid string) bool {
	ev.mu.Lock()
	defer ev.mu.Unlock()
	_, ok := ev.subs[sid]
	delete(ev.subs, sid)
	return ok
}

func (ev *Events) Notify(svc string, props []prop) {
	now := time.Now()
	var sids []string
	ev.mu.Lock()
	for k, v := range ev.subs {
		if v.expires.Before(now) {
			delete(ev.subs, k)
		} else if v.svc == svc {
			sids = append(sids, k)
		}
	}
	ev.mu.Unlock()
	for _, sid := range sids {
		go ev.send(sid, props)
	}
}

var eventClient = &http.Client{Timeout: 3 * time.Second}

func (ev *Events) send(sid string, props []prop) {
	ev.mu.Lock()
	s := ev.subs[sid]
	if s == nil {
		ev.mu.Unlock()
		return
	}
	seq := s.seq
	s.seq++
	urls := append([]string(nil), s.urls...)
	ev.mu.Unlock()
	var b strings.Builder
	b.WriteString(`<?xml version="1.0"?><e:propertyset xmlns:e="urn:schemas-upnp-org:event-1-0">`)
	for _, p := range props {
		fmt.Fprintf(&b, "<e:property><%s>%s</%s></e:property>", p.k, xesc(p.v), p.k)
	}
	b.WriteString("</e:propertyset>")
	for _, u := range urls {
		req, err := http.NewRequest("NOTIFY", u, strings.NewReader(b.String()))
		if err != nil {
			continue
		}
		req.Header.Set("CONTENT-TYPE", `text/xml; charset="utf-8"`)
		req.Header.Set("NT", "upnp:event")
		req.Header.Set("NTS", "upnp:propchange")
		req.Header.Set("SID", sid)
		req.Header.Set("SEQ", fmt.Sprint(seq))
		if resp, err := eventClient.Do(req); err == nil {
			resp.Body.Close()
			return
		}
	}
}

// --------------------------------------------------------------------------- //
// SSDP
// --------------------------------------------------------------------------- //

var mcastAddr = &net.UDPAddr{IP: net.IPv4(239, 255, 255, 250), Port: 1900}

func localIP(preferred string) string {
	if preferred != "" {
		return preferred
	}
	c, err := net.Dial("udp4", mcastAddr.String()) // no packet is sent
	if err != nil {
		return "127.0.0.1"
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).IP.String()
}

func ifaceFor(ip string) *net.Interface {
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.String() == ip {
				return &i
			}
		}
	}
	return nil
}

type SSDP struct {
	app     *App
	mu      sync.Mutex
	running bool
	tx      *net.UDPConn
	rx      *net.UDPConn
	types   []string
}

func NewSSDP(app *App) *SSDP {
	return &SSDP{app: app, types: []string{"upnp:rootdevice", DEVICE_TYPE, CDS, CMS, MRR}}
}

func (s *SSDP) udn() string      { return "uuid:" + s.app.cfg.Str("uuid") }
func (s *SSDP) location() string { return fmt.Sprintf("http://%s:%d/description.xml", s.app.ip, s.app.port) }

func (s *SSDP) targets() [][2]string {
	out := [][2]string{{s.udn(), s.udn()}}
	for _, t := range s.types {
		out = append(out, [2]string{t, s.udn() + "::" + t})
	}
	return out
}

func (s *SSDP) Start() error {
	tx, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP(s.app.ip)})
	if err != nil {
		tx, err = net.ListenUDP("udp4", nil)
		if err != nil {
			return err
		}
	}
	rx, err := net.ListenMulticastUDP("udp4", ifaceFor(s.app.ip), mcastAddr)
	if err != nil {
		tx.Close()
		return err
	}
	s.mu.Lock()
	s.tx, s.rx, s.running = tx, rx, true
	s.mu.Unlock()
	go s.listen()
	go s.announceLoop()
	logf("INFO", "SSDP active on %s", s.app.ip)
	return nil
}

func (s *SSDP) isRunning() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.running }

func (s *SSDP) announceLoop() {
	for i := 0; i < 3; i++ {
		s.notify("ssdp:alive")
		time.Sleep(time.Second)
	}
	for {
		for i := 0; i < 30; i++ {
			if !s.isRunning() {
				return
			}
			time.Sleep(time.Second)
		}
		s.notify("ssdp:alive")
	}
}

func (s *SSDP) notify(nts string) {
	for _, t := range s.targets() {
		msg := []string{"NOTIFY * HTTP/1.1", "HOST: 239.255.255.250:1900", "NT: " + t[0], "NTS: " + nts, "USN: " + t[1]}
		if nts == "ssdp:alive" {
			msg = append(msg, "CACHE-CONTROL: max-age=1800", "LOCATION: "+s.location(), "SERVER: "+SERVER_HEADER)
		}
		if _, err := s.tx.WriteToUDP([]byte(strings.Join(msg, "\r\n")+"\r\n\r\n"), mcastAddr); err != nil {
			logf("DEBUG", "SSDP notify: %v", err)
		}
	}
}

func (s *SSDP) listen() {
	buf := make([]byte, 4096)
	for {
		n, addr, err := s.rx.ReadFromUDP(buf)
		if err != nil {
			if !s.isRunning() {
				return
			}
			continue
		}
		text := string(buf[:n])
		if !strings.HasPrefix(text, "M-SEARCH") {
			continue
		}
		hdr := map[string]string{}
		for _, line := range strings.Split(text, "\r\n")[1:] {
			if k, v, ok := strings.Cut(line, ":"); ok {
				hdr[strings.ToUpper(strings.TrimSpace(k))] = strings.TrimSpace(v)
			}
		}
		st := hdr["ST"]
		mx := 1
		fmt.Sscan(hdr["MX"], &mx)
		mx = min(max(mx, 1), 5)
		var answers [][2]string
		for _, t := range s.targets() {
			if st == "ssdp:all" || t[0] == st {
				answers = append(answers, t)
			}
		}
		if len(answers) > 0 {
			delay := time.Duration(rand.Float64() * float64(min(mx, 2)) * 0.5 * float64(time.Second))
			time.AfterFunc(delay, func() { s.respond(addr, answers) })
		}
	}
}

func (s *SSDP) respond(addr *net.UDPAddr, answers [][2]string) {
	date := time.Now().UTC().Format(http.TimeFormat)
	for _, a := range answers {
		msg := []string{"HTTP/1.1 200 OK", "CACHE-CONTROL: max-age=1800", "DATE: " + date, "EXT:",
			"LOCATION: " + s.location(), "SERVER: " + SERVER_HEADER, "ST: " + a[0], "USN: " + a[1], "Content-Length: 0"}
		s.tx.WriteToUDP([]byte(strings.Join(msg, "\r\n")+"\r\n\r\n"), addr)
	}
}

func (s *SSDP) Stop() {
	if !s.isRunning() {
		return
	}
	s.notify("ssdp:byebye")
	s.mu.Lock()
	s.running = false
	s.mu.Unlock()
	s.rx.Close()
}
