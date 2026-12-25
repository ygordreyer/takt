package worker

import (
	"context"
	"errors"
	"net/netip"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"
)

// listeners are the listening TCP sockets of this account's processes
// (of every process, for root).
func listeners() ([]listener, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/sbin/lsof", "-nP", "-w", "-iTCP", "-sTCP:LISTEN", "-F", "pnt").Output()
	var exit *exec.ExitError
	if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 1 && ctx.Err() == nil) {
		return nil, err // it exits 1 when there are none
	}
	return parseLsofListeners(string(out)), nil
}

// parseLsofListeners reads lsof -F pnt: a p line for each process, then
// for each of its sockets a t line (IPv4 or IPv6) and an n line.
func parseLsofListeners(s string) []listener {
	var out []listener
	pid, v6 := 0, false
	for line := range strings.Lines(s) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		switch line[0] {
		case 'p':
			pid, _ = strconv.Atoi(line[1:])
		case 't':
			v6 = line == "tIPv6"
		case 'n':
			at := line[1:]
			if rest, ok := strings.CutPrefix(at, "*:"); ok {
				at = map[bool]string{true: "[::]:", false: "0.0.0.0:"}[v6] + rest
			}
			if addr, err := netip.ParseAddrPort(at); err == nil {
				out = append(out, listener{addr: netip.AddrPortFrom(addr.Addr().WithZone(""), addr.Port()), pid: pid})
			}
		}
	}
	return out
}

// withEnviron are the pids whose environment holds entry. macOS shows it
// for processes of this account, except those of its own programs.
func withEnviron(pids []int, entry string) []int {
	if len(pids) == 0 {
		return nil
	}
	list := make([]string, len(pids))
	for i, pid := range pids {
		list[i] = strconv.Itoa(pid)
	}
	raw, _ := exec.Command("/bin/ps", "eww", "-o", "pid=,command=", "-p", strings.Join(list, ",")).Output()
	var out []int
	for line := range strings.Lines(string(raw)) {
		f := strings.Fields(line)
		if len(f) > 1 && slices.Contains(f[1:], entry) {
			pid, _ := strconv.Atoi(f[0])
			out = append(out, pid)
		}
	}
	return out
}
