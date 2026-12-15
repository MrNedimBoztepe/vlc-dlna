package main

import (
	"fmt"
	"net"
	"syscall"
)

// arpDarwin reads the ARP table in-process: macOS shows it only to a process with Local Network permission,
// and a child like /usr/sbin/arp does not inherit that.
func arpDarwin(ip string) string {
	want := net.ParseIP(ip).To4()
	b, err := syscall.RouteRIB(syscall.NET_RT_FLAGS, syscall.RTF_LLINFO)
	if want == nil || err != nil {
		return ""
	}
	msgs, _ := syscall.ParseRoutingMessage(b)
	for _, m := range msgs {
		rm, ok := m.(*syscall.RouteMessage)
		if !ok {
			continue
		}
		sas, _ := syscall.ParseRoutingSockaddr(rm)
		if len(sas) < 2 {
			continue
		}
		dst, ok1 := sas[0].(*syscall.SockaddrInet4)
		dl, ok2 := sas[1].(*syscall.SockaddrDatalink)
		if !ok1 || !ok2 || !net.IP(dst.Addr[:]).Equal(want) || dl.Alen != 6 {
			continue
		}
		var a [6]byte
		for i := range a {
			a[i] = byte(dl.Data[int(dl.Nlen)+i])
		}
		return fmt.Sprintf("%x:%x:%x:%x:%x:%x", a[0], a[1], a[2], a[3], a[4], a[5])
	}
	return ""
}
