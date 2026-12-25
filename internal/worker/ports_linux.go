package worker

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// listeners are the listening TCP sockets of this machine whose processes
// this account may look into; the others are there with pid 0.
func listeners() ([]listener, error) {
	raw, err := os.ReadFile("/proc/net/tcp")
	if err != nil {
		return nil, err
	}
	raw6, _ := os.ReadFile("/proc/net/tcp6") // absent without IPv6
	socks := parseProcNetTCP(string(raw) + "\n" + string(raw6))
	if len(socks) == 0 {
		return nil, nil
	}
	owner := map[string]int{}
	fds, _ := filepath.Glob("/proc/[0-9]*/fd/[0-9]*")
	for _, fd := range fds {
		target, err := os.Readlink(fd)
		if err != nil || !strings.HasPrefix(target, "socket:[") {
			continue
		}
		inode := strings.TrimSuffix(strings.TrimPrefix(target, "socket:["), "]")
		if _, ok := socks[inode]; ok {
			owner[inode], _ = strconv.Atoi(strings.Split(fd, "/")[2])
		}
	}
	var out []listener
	for inode, addr := range socks {
		out = append(out, listener{addr: addr, pid: owner[inode]})
	}
	return out, nil
}

// parseProcNetTCP reads /proc/net/tcp and tcp6: the listening sockets, by inode.
func parseProcNetTCP(s string) map[string]netip.AddrPort {
	socks := map[string]netip.AddrPort{}
	for line := range strings.Lines(s) {
		f := strings.Fields(line)
		if len(f) < 10 || f[3] != "0A" {
			continue
		}
		host, port, ok := strings.Cut(f[1], ":")
		ip, err1 := hex.DecodeString(host)
		p, err2 := strconv.ParseUint(port, 16, 16)
		if !ok || err1 != nil || err2 != nil || len(ip)%4 != 0 {
			continue
		}
		for i := 0; i < len(ip); i += 4 { // each word is in the machine's own order
			binary.BigEndian.PutUint32(ip[i:], binary.NativeEndian.Uint32(ip[i:]))
		}
		if addr, ok := netip.AddrFromSlice(ip); ok {
			socks[f[9]] = netip.AddrPortFrom(addr.Unmap(), uint16(p))
		}
	}
	return socks
}

// withEnviron are the pids whose environment holds entry.
func withEnviron(pids []int, entry string) []int {
	var out []int
	for _, pid := range pids {
		raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/environ")
		if err != nil {
			continue
		}
		for _, kv := range bytes.Split(raw, []byte{0}) {
			if string(kv) == entry {
				out = append(out, pid)
				break
			}
		}
	}
	return out
}
