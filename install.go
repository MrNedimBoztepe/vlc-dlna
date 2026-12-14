package main

import (
	"embed"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

//go:embed extension/*.lua
var luaFiles embed.FS

const WATCH_INTF = "vlc_dlna_watch"

func exeName() string {
	if runtime.GOOS == "windows" {
		return "vlc-dlna.exe"
	}
	return "vlc-dlna"
}

// vlcDataDir is VLC's per-user folder that holds lua/extensions, lua/sd and lua/intf.
func vlcDataDir() string {
	home, _ := os.UserHomeDir()
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(home, "Library/Application Support/org.videolan.vlc")
	case "windows":
		return filepath.Join(os.Getenv("APPDATA"), "vlc")
	}
	if x := os.Getenv("XDG_DATA_HOME"); x != "" {
		return filepath.Join(x, "vlc")
	}
	return filepath.Join(home, ".local/share/vlc")
}

func vlcrcPath() string {
	home, _ := os.UserHomeDir()
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(home, "Library/Preferences/org.videolan.vlc/vlcrc")
	case "windows":
		return filepath.Join(os.Getenv("APPDATA"), "vlc", "vlcrc")
	}
	if x := os.Getenv("XDG_CONFIG_HOME"); x != "" {
		return filepath.Join(x, "vlc", "vlcrc")
	}
	return filepath.Join(home, ".config/vlc/vlcrc")
}

var luaTargets = map[string]string{
	"vlc_dlna.lua":       "extensions",
	"vlc_dlna_sd.lua":    "sd",
	"vlc_dlna_watch.lua": "intf",
}

// updateVlcrc adds "luaintf" to extraintf and sets lua-intf to the watcher; other entries stay.
// Returns the new text and a note (empty if all is fine).
func updateVlcrc(text string) (string, string) {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if text == "" {
		lines = nil
	}
	type kv struct {
		i   int
		val string
	}
	values := map[string]kv{}
	for i, line := range lines {
		if k, v, ok := strings.Cut(line, "="); ok && !strings.HasPrefix(line, "#") && !strings.HasPrefix(line, "[") {
			values[strings.TrimSpace(k)] = kv{i, strings.TrimSpace(v)}
		}
	}
	if lua := values["lua-intf"].val; lua != "" && lua != WATCH_INTF {
		return text, "lua-intf is already set to '" + lua + "'. The sidebar will then only update after restarting VLC."
	}
	var extra []string
	for _, x := range strings.Split(values["extraintf"].val, ":") {
		if x != "" {
			extra = append(extra, x)
		}
	}
	if !contains(extra, "luaintf") {
		extra = append(extra, "luaintf")
	}
	for _, p := range [][2]string{{"extraintf", strings.Join(extra, ":")}, {"lua-intf", WATCH_INTF}} {
		if v, ok := values[p[0]]; ok {
			lines[v.i] = p[0] + "=" + p[1]
		} else {
			lines = append(lines, p[0]+"="+p[1])
		}
	}
	return strings.Join(lines, "\n") + "\n", ""
}

// removeFromVlcrc undoes updateVlcrc.
func removeFromVlcrc(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		switch {
		case line == "lua-intf="+WATCH_INTF:
			lines[i] = "#lua-intf="
		case strings.HasPrefix(line, "extraintf="):
			var keep []string
			for _, x := range strings.Split(strings.TrimPrefix(line, "extraintf="), ":") {
				if x != "" && x != "luaintf" {
					keep = append(keep, x)
				}
			}
			lines[i] = "extraintf=" + strings.Join(keep, ":")
		}
	}
	return strings.Join(lines, "\n")
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".new"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	out.Close()
	return os.Rename(tmp, dst) // works even while the old binary is running
}

func stopRunningServer() {
	cfg := NewConfig(CONFIG_FILE)
	base := fmt.Sprintf("http://127.0.0.1:%d/api/", cfg.Int("port"))
	c := &http.Client{Timeout: 2 * time.Second}
	if r, err := c.Get(base + "shutdown?token=" + LoadToken()); err == nil {
		r.Body.Close()
		for i := 0; i < 20; i++ {
			time.Sleep(250 * time.Millisecond)
			if r, err := c.Get(base + "ping"); err != nil {
				return
			} else {
				r.Body.Close()
			}
		}
	}
}

func install(args []string) int {
	fs := flag.NewFlagSet("install", flag.ExitOnError)
	noVLC := fs.Bool("no-vlc", false, "only install the server, leave VLC untouched")
	noAuto := fs.Bool("no-autostart", false, "do not start the server at login")
	fs.Parse(args)

	os.MkdirAll(APP_DIR, 0o755)
	target := filepath.Join(APP_DIR, exeName())
	if selfPath() != target {
		stopRunningServer()
		if err := copyFile(selfPath(), target, 0o755); err != nil {
			fmt.Println("Error: cannot copy the program to", target+":", err)
			return 1
		}
	}
	fmt.Println("Server:      ", target)
	if !*noVLC {
		lua := filepath.Join(vlcDataDir(), "lua")
		for name, sub := range luaTargets {
			b, _ := luaFiles.ReadFile("extension/" + name)
			dir := filepath.Join(lua, sub)
			os.MkdirAll(dir, 0o755)
			if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
				fmt.Println("Error:", err)
				return 1
			}
		}
		fmt.Println("VLC scripts: ", lua)
		rc := vlcrcPath()
		old, _ := os.ReadFile(rc)
		nw, note := updateVlcrc(string(old))
		if note != "" {
			fmt.Println("Note:", note)
		} else if nw != string(old) {
			os.MkdirAll(filepath.Dir(rc), 0o755)
			if err := os.WriteFile(rc, []byte(nw), 0o644); err != nil {
				fmt.Println("Warning: VLC settings not changed, the sidebar will not update live:", err)
			} else {
				fmt.Println("VLC settings:", rc)
			}
		}
	}
	if !*noAuto {
		// run autostartSet from the installed copy so the login item points there
		if err := autostartSetFor(target); err != nil {
			fmt.Println("Warning: autostart not set:", err)
		}
	}
	if runtime.GOOS == "darwin" && !*noAuto {
		// start through launchd, exactly as at login, so missing Full Disk Access shows up now
		dom := fmt.Sprintf("gui/%d", os.Getuid())
		exec.Command("launchctl", "bootout", dom+"/de.vlc-dlna.server").Run()
		if out, err := exec.Command("launchctl", "bootstrap", dom, autostartFile()).CombinedOutput(); err != nil {
			fmt.Println("Warning: server not started:", strings.TrimSpace(string(out)))
		}
	} else if err := startDetached(target); err != nil {
		fmt.Println("Warning: server not started:", err)
	}
	switch runtime.GOOS {
	case "darwin":
		fmt.Println("Done. Restart VLC, then open VLC > Extensions > DLNA media server.")
		fmt.Println("Media on an external drive: System Settings > Privacy & Security > Full Disk Access >")
		fmt.Println("'+' > Cmd+Shift+G and add:", target)
	default:
		fmt.Println("Done. Restart VLC, then open View > DLNA media server.")
	}
	return 0
}

func autostartSetFor(exe string) error {
	saved := selfPathOverride
	selfPathOverride = exe
	defer func() { selfPathOverride = saved }()
	return autostartSet(true)
}

func uninstall() int {
	stopRunningServer()
	autostartSet(false)
	lua := filepath.Join(vlcDataDir(), "lua")
	for name, sub := range luaTargets {
		os.Remove(filepath.Join(lua, sub, name))
	}
	rc := vlcrcPath()
	if old, err := os.ReadFile(rc); err == nil {
		if nw := removeFromVlcrc(string(old)); nw != string(old) {
			os.WriteFile(rc, []byte(nw), 0o644)
		}
	}
	os.Remove(filepath.Join(APP_DIR, exeName()))
	fmt.Println("Removed from VLC and autostart. Settings and cache stay in", APP_DIR)
	return 0
}
