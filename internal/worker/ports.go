package worker

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"takt.now/takt/internal/forward"
	"takt.now/takt/internal/model"
)

// A port a job opens on this machine is forwarded to its submitter
// (package forward) over the link this worker dialed, so nothing here
// listens for it. Only ports the job's own processes listen on are
// reachable: never another job's, or a service of this machine.

// listener is a TCP port a process of this machine listens on.
type listener struct {
	addr netip.AddrPort
	pid  int
}

var forwards forward.Endpoint

// assignPorts gives each port the submitter wants forwarded a port of this
// machine: the same one, or a free one when something here has it already
// (two jobs that both want 3000). The job reads it from TAKT_PORT_<port>,
// and the first also from PORT unless its environment sets that itself.
func assignPorts(req *ExecRequest) (notes []string) {
	if len(req.ForwardPorts) == 0 {
		return nil
	}
	taken := portsOfOtherAttempts(AttemptKey(req.JobID, req.Attempt))
	hasPort := slices.ContainsFunc(req.Env, func(kv string) bool { return strings.HasPrefix(kv, "PORT=") })
	for i, want := range req.ForwardPorts {
		port := want
		if taken[port] || !forward.Free(port) {
			free, err := freePort(taken)
			if err != nil {
				notes = append(notes, fmt.Sprintf("port %d is taken on this machine, and no other could be found: %v", want, err))
			} else {
				port = free
				notes = append(notes, fmt.Sprintf("port %d is taken on this machine: this job gets %d for it, in TAKT_PORT_%d%s", want, port, want, map[bool]string{true: " and PORT"}[i == 0 && !hasPort]))
			}
		}
		taken[port] = true
		req.Ports = append(req.Ports, forward.Port{Port: port, For: want})
		req.Env = append(req.Env, fmt.Sprintf("TAKT_PORT_%d=%d", want, port))
		if i == 0 && !hasPort {
			req.Env = append(req.Env, fmt.Sprintf("PORT=%d", port))
		}
	}
	return notes
}

func freePort(taken map[int]bool) (int, error) {
	for range 50 {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			return 0, err
		}
		port := ln.Addr().(*net.TCPAddr).Port
		_ = ln.Close()
		if !taken[port] && forward.Free(port) {
			return port, nil
		}
	}
	return 0, errors.New("every port tried was taken")
}

// portsOfOtherAttempts are the ports given to attempts that still run here,
// which they may not have opened yet.
func portsOfOtherAttempts(self string) map[int]bool {
	taken := map[int]bool{}
	root := filepath.Dir(JobRuntimeDir("job", 0))
	dirs, _ := os.ReadDir(root)
	for _, entry := range dirs {
		dir := filepath.Join(root, entry.Name())
		if !entry.IsDir() || entry.Name() == self || fileExists(filepath.Join(dir, "result.json")) {
			continue
		}
		var req ExecRequest
		if readNativeRequest(dir, &req) != nil || len(req.Ports) == 0 {
			continue
		}
		st, err := os.Stat(filepath.Join(dir, "req.json"))
		starting := err == nil && time.Since(st.ModTime()) < time.Minute
		if !starting && !isDetachedRunnerAlive(dir, req.JobID, req.Attempt) {
			continue // it ended without a result: this machine restarted
		}
		for _, p := range req.Ports {
			taken[p.Port] = true
		}
	}
	return taken
}

// jobPorts are the ports the attempt's processes listen on now.
func jobPorts(jobID string, attempt int) ([]forward.Port, error) {
	req, own, _, err := attemptListeners(jobID, attempt)
	if err != nil {
		return nil, err
	}
	ports := []forward.Port{}
	for _, l := range own {
		p := forward.Port{Port: int(l.addr.Port())}
		if i := slices.IndexFunc(req.Ports, func(a forward.Port) bool { return a.Port == p.Port }); i >= 0 {
			p.For = req.Ports[i].For
		}
		if !slices.Contains(ports, p) {
			ports = append(ports, p)
		}
	}
	slices.SortFunc(ports, func(a, b forward.Port) int { return a.Port - b.Port })
	return ports, nil
}

// attemptListeners are the listening ports of a running attempt, and
// everyone else's on this machine as far as this account sees them.
func attemptListeners(jobID string, attempt int) (req ExecRequest, own, others []listener, err error) {
	dir := JobRuntimeDir(jobID, attempt)
	if err := readNativeRequest(dir, &req); err != nil {
		return req, nil, nil, errors.New("this machine has no such job")
	}
	if fileExists(filepath.Join(dir, "result.json")) {
		return req, nil, nil, errors.New("the job ended")
	}
	switch {
	case req.Container != nil:
		return req, nil, nil, errors.New("it runs in a container, and Takt forwards only the ports of native jobs")
	case runsInVM(req):
		return req, nil, nil, errors.New("it runs in a VM, and Takt forwards only the ports of native jobs")
	}
	all, err := listeners()
	if err != nil {
		return req, nil, nil, fmt.Errorf("list this machine's listening ports: %w", err)
	}
	pids := map[int]bool{}
	for _, l := range all {
		pids[l.pid] = false
	}
	markJobPIDs(dir, req, pids)
	for _, l := range all {
		if pids[l.pid] {
			own = append(own, l)
		} else {
			others = append(others, l)
		}
	}
	return req, own, others, nil
}

// verified remembers for a moment which addresses belong to which job: a
// browser opens many connections at once, and looking costs a process.
var verified struct {
	sync.Mutex
	at map[string]verifiedPort
}

type verifiedPort struct {
	addrs []netip.AddrPort
	until time.Time
}

const verifiedFor = 5 * time.Second

func jobPortAddrs(jobID string, attempt, port int) ([]netip.AddrPort, error) {
	key := AttemptKey(jobID, attempt) + ":" + strconv.Itoa(port)
	verified.Lock()
	v, ok := verified.at[key]
	verified.Unlock()
	if ok && time.Now().Before(v.until) {
		return v.addrs, nil
	}
	_, own, others, err := attemptListeners(jobID, attempt)
	if err != nil {
		return nil, err
	}
	addrs := reachable(own, others, uint16(port))
	if len(addrs) == 0 {
		return nil, fmt.Errorf("the job doesn't listen on port %d", port)
	}
	verified.Lock()
	defer verified.Unlock()
	if verified.at == nil || len(verified.at) > 1000 {
		verified.at = map[string]verifiedPort{}
	}
	verified.at[key] = verifiedPort{addrs: addrs, until: time.Now().Add(verifiedFor)}
	return addrs, nil
}

// reachable are the addresses that lead to the job's own listeners at
// port. Where the job listens on every address and another process on
// 127.0.0.1 alone, that address leads to the other: it is left out.
func reachable(own, others []listener, port uint16) []netip.AddrPort {
	var addrs []netip.AddrPort
	add := func(ip netip.Addr, exact bool) {
		at := netip.AddrPortFrom(ip, port)
		foreign := !exact && slices.ContainsFunc(others, func(l listener) bool { return l.addr == at })
		if !foreign && !slices.Contains(addrs, at) {
			addrs = append(addrs, at)
		}
	}
	v4, v6 := netip.AddrFrom4([4]byte{127, 0, 0, 1}), netip.IPv6Loopback()
	for _, l := range own {
		ip := l.addr.Addr()
		switch {
		case l.addr.Port() != port:
		case !ip.IsUnspecified():
			add(ip, true)
		case ip.Is4():
			add(v4, false)
		default:
			add(v6, false)
			if !slices.ContainsFunc(others, func(l listener) bool {
				return l.addr == netip.AddrPortFrom(netip.IPv4Unspecified(), port)
			}) {
				add(v4, false) // most listen on both this way
			}
		}
	}
	return addrs
}

func dialJobPort(ctx context.Context, jobID string, attempt, port int) (net.Conn, error) {
	addrs, err := jobPortAddrs(jobID, attempt, port)
	if err != nil {
		return nil, err
	}
	var last error
	for _, a := range addrs {
		conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", a.String())
		if err == nil {
			return conn, nil
		}
		last = err
	}
	return nil, fmt.Errorf("the job's port %d: %w", port, last)
}

// portNotes is what the job's log says of the ports it was given.
func portNotes(notes []string) string {
	var b strings.Builder
	for _, n := range notes {
		b.WriteString("takt: " + n + "\n")
	}
	return b.String()
}

// runsInVM says whether runExec runs req in a VM of this machine, where
// its ports aren't this machine's.
func runsInVM(req ExecRequest) bool {
	needs := model.Needs{Features: req.Features}
	if req.SnapshotRef == "" || req.RepoID == "" || needs.LinuxHost() {
		return false
	}
	switch runtime.GOOS {
	case "darwin":
		return !req.NativeMac
	case "windows":
		return inWindowsVM(req) && os.Getenv(ephemeralEnv) == ""
	}
	return true
}
