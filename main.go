// VLC-DLNA: a DLNA/UPnP media server that comes with a VLC extension.
//
//   - one program, no runtime to install; transcoding, subtitles and thumbnails via ffmpeg or VLC
//   - SSDP discovery, ContentDirectory (Browse/Search/DestroyObject), ConnectionManager,
//     X_MS_MediaReceiverRegistrar (Xbox), Samsung extensions
//   - renderer profiles (Samsung, LG, Sony, Panasonic, Philips, PlayStation, Xbox, ...)
//   - delete files via UPnP DestroyObject, the web interface or the VLC extension
package main

import (
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// --------------------------------------------------------------------------- //
// Logging
// --------------------------------------------------------------------------- //

var (
	logger  *log.Logger
	verbose bool
	logMu   sync.Mutex
)

func logf(level, format string, args ...any) {
	if level == "DEBUG" && !verbose {
		return
	}
	logMu.Lock()
	defer logMu.Unlock()
	if logger == nil {
		logger = log.New(os.Stderr, "", 0)
	}
	logger.Printf("%s %s %s", time.Now().Format("2006-01-02 15:04:05.000"), level, fmt.Sprintf(format, args...))
}

func sprintf(f string, a ...any) string { return fmt.Sprintf(f, a...) }
func itoa(n int) string                 { return strconv.Itoa(n) }

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// --------------------------------------------------------------------------- //
// Autostart at login
// --------------------------------------------------------------------------- //

func autostartFile() string {
	home, _ := os.UserHomeDir()
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(home, "Library/LaunchAgents/de.vlc-dlna.server.plist")
	case "windows":
		return filepath.Join(os.Getenv("APPDATA"), `Microsoft\Windows\Start Menu\Programs\Startup\vlc-dlna.cmd`)
	}
	return filepath.Join(home, ".config/autostart/vlc-dlna.desktop")
}

func autostartEnabled() bool { return exists(autostartFile()) }

var selfPathOverride string

func selfPath() string {
	if selfPathOverride != "" {
		return selfPathOverride
	}
	p, err := os.Executable()
	if err != nil {
		return os.Args[0]
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

func autostartSet(enable bool) error {
	f := autostartFile()
	if !enable {
		if exists(f) {
			return os.Remove(f)
		}
		return nil
	}
	os.MkdirAll(filepath.Dir(f), 0o755)
	exe := selfPath()
	var content string
	switch runtime.GOOS {
	case "darwin":
		content = `<?xml version="1.0" encoding="UTF-8"?>` + "\n" +
			`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n" +
			`<plist version="1.0"><dict><key>Label</key><string>de.vlc-dlna.server</string>` +
			`<key>ProgramArguments</key><array><string>` + xesc(exe) + `</string></array>` +
			`<key>RunAtLoad</key><true/></dict></plist>` + "\n"
	case "windows":
		content = "@echo off\r\nstart \"\" \"" + exe + "\"\r\n"
	default:
		content = "[Desktop Entry]\nType=Application\nName=VLC-DLNA media server\nExec=" + exe +
			"\nX-GNOME-Autostart-enabled=true\n"
	}
	return os.WriteFile(f, []byte(content), 0o644)
}

// --------------------------------------------------------------------------- //
// Start
// --------------------------------------------------------------------------- //

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "install":
			os.Exit(install(os.Args[2:]))
		case "uninstall":
			os.Exit(uninstall())
		case "version", "--version":
			fmt.Println("vlc-dlna", VERSION)
			return
		}
	}
	fs := flag.NewFlagSet("vlc-dlna", flag.ExitOnError)
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: vlc-dlna [options]          run the media server")
		fmt.Fprintln(os.Stderr, "       vlc-dlna install [--no-vlc]  install into VLC and enable autostart")
		fmt.Fprintln(os.Stderr, "       vlc-dlna uninstall           remove from VLC and disable autostart")
		fs.PrintDefaults()
	}
	port := fs.Int("port", 0, "HTTP port (default from config, 9050)")
	name := fs.String("name", "", "server name")
	var shares multiFlag
	fs.Var(&shares, "share", "share a folder (repeatable)")
	noSSDP := fs.Bool("no-ssdp", false, "no network discovery (tests)")
	fs.BoolVar(&verbose, "v", false, "verbose log")
	fs.Parse(os.Args[1:])
	os.Exit(serve(*port, *name, shares, *noSSDP))
}

func serve(port int, name string, shares []string, noSSDP bool) int {
	os.MkdirAll(APP_DIR, 0o755)
	if lf, err := os.OpenFile(LOG_FILE, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
		logger = log.New(io.MultiWriter(lf, os.Stderr), "", 0)
	}
	cfg := NewConfig(CONFIG_FILE)
	if name != "" {
		cfg.Set("name", name)
	}
	if len(shares) > 0 {
		cur := cfg.List("shares")
		for _, s := range shares {
			s = realPath(expandUser(s))
			found := false
			for _, c := range cur {
				found = found || asStr(c) == s
			}
			if !found {
				cur = append(cur, s)
			}
		}
		cfg.Set("shares", cur)
	}
	if port == 0 {
		port = cfg.Int("port")
	}
	ip := localIP(cfg.Str("bind_ip"))
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		logf("ERROR", "Port %d in use (%v) - is the server already running?", port, err)
		return 2
	}
	app := NewApp(cfg, port, ip)
	s := &Server{app: app, seen: map[string]time.Time{}}
	s.srv = &http.Server{Handler: s, ReadHeaderTimeout: 30 * time.Second}
	if !noSSDP {
		if err := app.ssdp.Start(); err != nil {
			logf("ERROR", "SSDP could not start (%v) - devices may not find the server automatically", err)
		}
	}
	app.lib.Recent()
	app.meta.Rescan(false)
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() { <-sig; s.Shutdown(false) }()
	vlc := findVLC(cfg)
	if vlc == "" {
		vlc = "NOT FOUND"
	}
	logf("INFO", "%s running: http://%s:%d/web  (VLC: %s)", cfg.Str("name"), ip, port, vlc)
	s.srv.Serve(ln)
	app.meta.flush()
	if s.restart {
		logf("INFO", "Server restarting ...")
		restartSelf()
	}
	logf("INFO", "Server stopped")
	return 0
}
