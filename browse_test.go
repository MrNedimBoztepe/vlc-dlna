package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestBrowseTxtFormat checks the text format of /api/browse.txt, which the VLC extension
// (vlc_dlna.lua, fill_browser) reads by column position. Starts a real server with a test share.
// Needs ffmpeg and ffprobe for the test video and its duration.
func TestBrowseTxtFormat(t *testing.T) {
	ffmpeg, ffprobe := lookTool("ffmpeg"), lookTool("ffprobe")
	if ffmpeg == "" || ffprobe == "" {
		t.Skip("ffmpeg/ffprobe not found")
	}
	tmp := t.TempDir()
	home, media := filepath.Join(tmp, "home"), filepath.Join(tmp, "media")
	os.MkdirAll(filepath.Join(home, "cache"), 0o755)
	os.MkdirAll(media, 0o755)
	media = realPath(media)
	film := filepath.Join(media, "Test.Film.2020.mp4")
	tabbed := filepath.Join(media, "With\tTab.mp4") // a tab in the name must not shift a column
	for _, f := range []string{film, tabbed} {
		out, err := exec.Command(ffmpeg, "-v", "error", "-f", "lavfi", "-i", "color=c=black:s=64x64:d=120",
			"-c:v", "libx264", "-preset", "ultrafast", "-y", f).CombinedOutput()
		if err != nil {
			t.Fatalf("ffmpeg: %v %s", err, out)
		}
	}
	// half watched -> the server shows "Resume from ..." (RS row with a start second)
	writeJSON(filepath.Join(home, "cache", "watch.json"), map[string]Watch{
		film: {Progress: 0.5, Last: float64(time.Now().Unix())}})

	port := startServer(t, home, media, filepath.Dir(ffprobe))

	get := func(oid string) ([]string, error) {
		r, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/api/browse.txt?id=%s", port, url.QueryEscape(oid)))
		if err != nil {
			return nil, err
		}
		defer r.Body.Close()
		b, _ := io.ReadAll(r.Body)
		return strings.Split(string(b), "\n"), nil
	}
	// wait until the server runs and ffprobe knows the duration (no RS row before that)
	var rows []string
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		root, err := get("0")
		if err == nil {
			for _, l := range root[1:] {
				c := strings.Split(l, "\t")
				if len(c) > 2 && strings.HasPrefix(c[2], "📁  media") {
					rows, _ = get(c[1])
				}
			}
		}
		if hasRS(rows) {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if len(rows) == 0 {
		t.Fatal("share not found in browse.txt")
	}

	if n := len(strings.Split(rows[0], "\t")); n != 3 {
		t.Errorf("header: id, title, parent id; got %d columns", n)
	}
	var resume, plain [][]string
	for _, line := range rows[1:] {
		c := strings.Split(line, "\t")
		if len(c) != 6 {
			t.Fatalf("6 columns expected: %q", line)
		}
		if c[0] != "D" && c[0] != "F" {
			t.Errorf("column 1 must be D or F: %q", line)
		}
		if c[0] == "F" {
			if !strings.HasPrefix(c[4], "http://") {
				t.Errorf("column 5 is the URL: %q", line)
			}
			if strings.HasPrefix(c[1], "RS:") {
				resume = append(resume, c)
			} else {
				plain = append(plain, c)
			}
		}
	}
	if len(resume) != 1 {
		t.Fatalf("exactly one resume row expected, got %d", len(resume))
	}
	r := resume[0]
	if r[3] != film {
		t.Errorf("column 4: local path, got %q", r[3])
	}
	if s, err := strconv.Atoi(r[5]); err != nil || s < 30 || s > 60 {
		t.Errorf("column 6: start second, got %q", r[5])
	}
	if !strings.Contains(r[2], "Resume") {
		t.Errorf("label should say Resume: %q", r[2])
	}
	var tabRows int
	for _, c := range plain {
		if c[5] != "" {
			t.Errorf("plain files have no start second: %q", c)
		}
		if c[3] != film {
			tabRows++
			if c[3] != "" {
				t.Errorf("path with a tab: column 4 must be empty so VLC uses the URL, got %q", c[3])
			}
		}
	}
	if tabRows != 1 {
		t.Errorf("one row for the file with a tab expected, got %d", tabRows)
	}
}

func hasRS(rows []string) bool {
	for _, l := range rows {
		if c := strings.Split(l, "\t"); len(c) > 1 && strings.HasPrefix(c[1], "RS:") {
			return true
		}
	}
	return false
}

func lookTool(name string) string {
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	for _, d := range []string{"/opt/homebrew/bin", "/usr/local/bin"} {
		if p := filepath.Join(d, name); exists(p) {
			return p
		}
	}
	return ""
}

func freePort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func TestUpdateVlcrc(t *testing.T) {
	nw, note := updateVlcrc("[core]\n#extraintf=\nextraintf=http\n[lua]\n#lua-intf=dummy\n")
	if !strings.Contains(nw, "extraintf=http:luaintf") || !strings.Contains(nw, "lua-intf=vlc_dlna_watch") || note != "" {
		t.Errorf("merge failed: %q %q", nw, note)
	}
	if again, _ := updateVlcrc(nw); again != nw {
		t.Error("second run must not change anything")
	}
	if _, note := updateVlcrc("lua-intf=cli\n"); note == "" {
		t.Error("must not overwrite another lua-intf")
	}
	if got, _ := updateVlcrc(""); got != "extraintf=luaintf\nlua-intf=vlc_dlna_watch\n" {
		t.Errorf("empty file: %q", got)
	}
	if back := removeFromVlcrc(nw); strings.Contains(back, "luaintf") || strings.Contains(back, "lua-intf=vlc_dlna_watch") {
		t.Errorf("uninstall left entries: %q", back)
	}
}

func TestParseEpisodeAndMovie(t *testing.T) {
	ep := parseEpisode("/m/Show.Name.S01E02.Pilot.1080p.mkv", "/m")
	if ep == nil || ep.show != "Show Name" || ep.season != 1 || ep.num != 2 || ep.title != "Pilot" {
		t.Errorf("episode: %+v", ep)
	}
	if ep := parseEpisode("/m/Show/Season 1/1x05.mkv", "/m"); ep == nil || ep.show != "Show" || ep.num != 5 {
		t.Errorf("episode from folder: %+v", ep)
	}
	if got := movieTitle("/m/The.Godfather.1972.German.1080p.BluRay.x264.mkv"); got != "The Godfather (1972)" {
		t.Errorf("movie title: %q", got)
	}
}

// startServer builds the program and runs it with its own home and share; it stops when the test ends.
func startServer(t *testing.T, home, share, extraPath string) int {
	exe := filepath.Join(t.TempDir(), exeName())
	if out, err := exec.Command("go", "build", "-o", exe, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	port := freePort(t)
	cmd := exec.Command(exe, "-no-ssdp", "-port", strconv.Itoa(port), "-share", share)
	cmd.Env = append(os.Environ(), "VLC_DLNA_HOME="+home,
		"PATH="+extraPath+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	for i := 0; i < 50; i++ {
		if r, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/api/ping", port)); err == nil {
			r.Body.Close()
			return port
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("server did not start")
	return 0
}

// TestDeleteStaysInShares: the delete API must never touch files outside the shared folders.
func TestDeleteStaysInShares(t *testing.T) {
	tmp := realPath(t.TempDir())
	home, share, outside := filepath.Join(tmp, "home"), filepath.Join(tmp, "share"), filepath.Join(tmp, "outside.mp4")
	os.MkdirAll(home, 0o755)
	os.MkdirAll(share, 0o755)
	inside := filepath.Join(share, "inside.mp4")
	for _, f := range []string{inside, outside} {
		os.WriteFile(f, []byte("x"), 0o644)
	}
	link := filepath.Join(share, "link.mp4")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	writeJSON(filepath.Join(home, "config.json"), map[string]any{"delete_mode": "permanent"})
	port := startServer(t, home, share, "")
	token := strings.TrimSpace(string(must(os.ReadFile(filepath.Join(home, "token")))))
	del := func(p string) string {
		r, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/api/delete?path=%s&token=%s", port, url.QueryEscape(p), token))
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		return string(must(io.ReadAll(r.Body)))
	}
	for _, p := range []string{filepath.Join(share, "..", "outside.mp4"), link, outside} {
		if r := del(p); !strings.HasPrefix(r, "ERROR") {
			t.Errorf("delete %s: want ERROR, got %q", p, r)
		}
	}
	if !exists(outside) {
		t.Fatal("file outside the share was deleted")
	}
	if r := del(inside); !strings.HasPrefix(r, "OK") || exists(inside) {
		t.Errorf("delete inside the share failed: %q", r)
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func TestHostAllowed(t *testing.T) {
	for host, want := range map[string]bool{
		"127.0.0.1:9050": true, "localhost:9050": true, "[::1]:9050": true, "192.168.1.5:9050": true,
		"192.168.1.5": true, "": true, "attacker.example:9050": false, "localhost.attacker.example": false,
	} {
		if got := hostAllowed(host); got != want {
			t.Errorf("hostAllowed(%q) = %v, want %v", host, got, want)
		}
	}
}

// TestBrokenConfigIsKept: a config with a JSON error must not be replaced by the defaults.
func TestBrokenConfigIsKept(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	broken := `{"name":"Mine","shares":["/tmp"],}`
	os.WriteFile(path, []byte(broken), 0o644)
	NewConfig(path)
	if got, err := os.ReadFile(path + ".broken"); err != nil || string(got) != broken {
		t.Errorf("broken config not kept: %q %v", got, err)
	}
}

// TestVariantMustBeOffered: an X id may only carry a variant the server lists itself.
func TestVariantMustBeOffered(t *testing.T) {
	tmp := realPath(t.TempDir())
	share := filepath.Join(tmp, "share")
	os.MkdirAll(share, 0o755)
	os.WriteFile(filepath.Join(share, "movie.mkv"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(share, "movie.de.srt"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(tmp, "secret.srt"), []byte("x"), 0o644)
	cfg := NewConfig(filepath.Join(tmp, "config.json"))
	cfg.Set("shares", []any{share})
	l := NewLibrary(cfg)
	key := l.Shares()[0].Key
	for v, want := range map[string]bool{"none": true, "sub:movie.de.srt": true, "sub:../secret.srt": false, "atrack:-1": false} {
		if got := l.Get(makeID("X", key, "movie.mkv", v)) != nil; got != want {
			t.Errorf("variant %q: got entry %v, want %v", v, got, want)
		}
	}
}

// TestReversedRange: "bytes=5-1" has no valid bytes and must get 416, not an empty 206.
func TestReversedRange(t *testing.T) {
	tmp := realPath(t.TempDir())
	home, share := filepath.Join(tmp, "home"), filepath.Join(tmp, "share")
	os.MkdirAll(home, 0o755)
	os.MkdirAll(share, 0o755)
	os.WriteFile(filepath.Join(share, "clip.mp4"), []byte("0123456789"), 0o644)
	port := startServer(t, home, share, "")
	key := NewLibrary(NewConfig(filepath.Join(home, "config.json"))).Shares()[0].Key
	u := fmt.Sprintf("http://127.0.0.1:%d/media/%s/clip.mp4", port, makeID("S", key, "clip.mp4"))
	for rng, want := range map[string]int{"bytes=5-1": 416, "bytes=2-4": 206} {
		req, _ := http.NewRequest("GET", u, nil)
		req.Header.Set("Range", rng)
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != want {
			t.Errorf("%s: got %d, want %d", rng, r.StatusCode, want)
		}
	}
}

// TestSharePerDevice: with share_per_device a LAN device sees only its share (here the default),
// cannot fetch an item of another share by its ID, and this computer still sees everything.
func TestSharePerDevice(t *testing.T) {
	tmp := realPath(t.TempDir())
	kids, private := filepath.Join(tmp, "kids"), filepath.Join(tmp, "private")
	for _, d := range []string{kids, private} {
		os.MkdirAll(d, 0o755)
		os.WriteFile(filepath.Join(d, "clip.mp4"), []byte("x"), 0o644)
	}
	cfg := NewConfig(filepath.Join(tmp, "config.json"))
	cfg.Set("shares", []any{kids, private})
	cfg.Set("share_per_device", true)
	app := &App{cfg: cfg, lib: NewLibrary(cfg), ip: "192.0.2.1"}
	privKey := app.lib.Shares()[1].Key
	privItem := makeID("S", privKey, "clip.mp4")
	lan := func(ip string) *Library {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = ip + ":5000"
		return (&req{s: &Server{app: app}, r: r}).lib()
	}
	// 192.0.2.77 has no ARP entry, so it is an unknown device
	if n := len(lan("192.0.2.77").Children("0")); n != 0 {
		t.Errorf("unknown device without a default sees %d entries, want 0", n)
	}
	cfg.Set("device_shares", map[string]any{"default": kids})
	dev := lan("192.0.2.77")
	if s := dev.Shares(); len(s) != 1 || s[0].Path != kids {
		t.Errorf("device sees shares %v, want only %s", s, kids)
	}
	if dev.Get(privItem) != nil {
		t.Error("device can open an item of a share it must not see")
	}
	if lan("127.0.0.1").Get(privItem) == nil || lan("192.0.2.1").Get(privItem) == nil {
		t.Error("this computer must see every share")
	}
	if got := normMAC("? (192.168.1.5) at 0:7a:a4:cb:48:fc on en1"); got != "00:7a:a4:cb:48:fc" {
		t.Errorf("normMAC macOS = %q", got)
	}
	if got := normMAC("  192.168.1.5   0A-7A-A4-CB-48-FC   dynamic"); got != "0a:7a:a4:cb:48:fc" {
		t.Errorf("normMAC Windows = %q", got)
	}
	if got := normMAC("2:0:0:0:0:0"); got != "" {
		t.Errorf("the masked macOS address must not count as a MAC, got %q", got)
	}
}

// TestStopEndsPausedStream: a paused device reads nothing, so the server's write blocks. Stop must end it anyway.
func TestStopEndsPausedStream(t *testing.T) {
	tmp := realPath(t.TempDir())
	home, share := filepath.Join(tmp, "home"), filepath.Join(tmp, "share")
	os.MkdirAll(home, 0o755)
	os.MkdirAll(share, 0o755)
	clip := filepath.Join(share, "clip.mp4")
	os.WriteFile(clip, nil, 0o644)
	os.Truncate(clip, 64<<20) // more than the socket buffers hold
	port := startServer(t, home, share, "")
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	key := NewLibrary(NewConfig(filepath.Join(home, "config.json"))).Shares()[0].Key
	media, err := http.Get(base + "/media/" + makeID("S", key, "clip.mp4") + "/clip.mp4")
	if err != nil {
		t.Fatal(err)
	}
	defer media.Body.Close() // never read: the device is paused
	streams := func() []map[string]any {
		r, err := http.Get(base + "/api/status")
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		var st struct{ Streams []map[string]any }
		json.NewDecoder(r.Body).Decode(&st)
		return st.Streams
	}
	s := streams()
	if len(s) != 1 {
		t.Fatalf("got %d streams, want 1", len(s))
	}
	token, _ := os.ReadFile(filepath.Join(home, "token"))
	req, _ := http.NewRequest("POST", base+"/api/stream/stop?id="+s[0]["id"].(string), nil)
	req.Header.Set("X-Token", strings.TrimSpace(string(token)))
	if r, err := http.DefaultClient.Do(req); err != nil || r.StatusCode != 200 {
		t.Fatalf("stop: %v %v", r, err)
	}
	for i := 0; i < 20; i++ {
		if len(streams()) == 0 {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Error("the stream is still open 2 s after stop")
}
