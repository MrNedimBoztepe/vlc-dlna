package main

import (
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

// MAC addresses come from the system's ARP table, so a device keeps its share when the router gives it a new IP.
// shortcut: works only for devices in the same network segment (no router in between), which a home network is.

var macRe = regexp.MustCompile(`(?i)\b([0-9a-f]{1,2})[:-]([0-9a-f]{1,2})[:-]([0-9a-f]{1,2})[:-]([0-9a-f]{1,2})[:-]([0-9a-f]{1,2})[:-]([0-9a-f]{1,2})\b`)

type macEntry struct {
	mac string
	ts  time.Time
}

var macCache sync.Map // ip -> macEntry

// normMAC turns "a:b:c:d:e:f" (macOS) or "0A-0B-…" (Windows) into "0a:0b:0c:0d:0e:0f".
func normMAC(s string) string {
	m := macRe.FindStringSubmatch(s)
	if m == nil {
		return ""
	}
	parts := make([]string, 6)
	for i := range parts {
		p := strings.ToLower(m[i+1])
		if len(p) == 1 {
			p = "0" + p
		}
		parts[i] = p
	}
	mac := strings.Join(parts, ":")
	// 02:00:00:00:00:00 is what macOS shows without Local Network permission: the same for every device
	if mac == "00:00:00:00:00:00" || mac == "ff:ff:ff:ff:ff:ff" || mac == "02:00:00:00:00:00" {
		return ""
	}
	return mac
}

// arpLine returns the ARP table line for ip, or "".
func arpLine(ip string) string {
	if runtime.GOOS == "linux" {
		b, _ := os.ReadFile("/proc/net/arp")
		for _, l := range strings.Split(string(b), "\n") {
			if f := strings.Fields(l); len(f) >= 4 && f[0] == ip {
				return f[3]
			}
		}
		return ""
	}
	if runtime.GOOS == "darwin" {
		return arpDarwin(ip)
	}
	c := exec.Command("arp", "-a", ip) // Windows
	hideWindow(c)
	out, _ := c.Output()
	for _, l := range strings.Split(string(out), "\n") {
		for _, f := range strings.Fields(l) {
			if (f == ip || f == "("+ip+")") && macRe.MatchString(l) {
				return l
			}
		}
	}
	return ""
}

// macFor returns the MAC address of a LAN device, "" if unknown. Cached for a minute.
func macFor(ip string) string {
	if v, ok := macCache.Load(ip); ok && time.Since(v.(macEntry).ts) < time.Minute {
		return v.(macEntry).mac
	}
	mac := normMAC(arpLine(ip))
	if mac != "" { // an unknown device is asked again on its next request
		macCache.Store(ip, macEntry{mac, time.Now()})
	}
	return mac
}
