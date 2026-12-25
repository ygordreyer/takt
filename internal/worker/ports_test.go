package worker

import (
	"encoding/json"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"takt.now/takt/internal/forward"
	"takt.now/takt/internal/model"
)

func listenPort(t *testing.T, addr string) int {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Skipf("%s: %v", addr, err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln.Addr().(*net.TCPAddr).Port
}

// Two jobs that want one port each get their own, also before the first
// has opened it, and the job reads which from its environment.
func TestAssignPorts(t *testing.T) {
	setTestHome(t)
	busy := listenPort(t, "127.0.0.1:0")
	idle, err := freePort(map[int]bool{busy: true})
	if err != nil {
		t.Fatal(err)
	}
	first := ExecRequest{JobID: "one", ForwardPorts: []int{idle, busy}}
	notes := assignPorts(&first)
	if first.Ports[0] != (forward.Port{Port: idle, For: idle}) || first.Ports[1].For != busy || first.Ports[1].Port == busy {
		t.Fatalf("ports %+v", first.Ports)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "taken") {
		t.Fatalf("notes %q", notes)
	}
	env := strings.Join(first.Env, " ")
	if want := envWant("PORT", idle) + " "; !strings.Contains(env+" ", want) || !strings.Contains(env, envWant("TAKT_PORT_"+strconv.Itoa(busy), first.Ports[1].Port)) {
		t.Fatalf("env %s", env)
	}
	dir := JobRuntimeDir("one", 0)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(first)
	if err := os.WriteFile(filepath.Join(dir, "req.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	second := ExecRequest{JobID: "two", ForwardPorts: []int{idle}, Env: []string{"PORT=7"}}
	assignPorts(&second)
	if second.Ports[0].Port == idle || slices.ContainsFunc(second.Env[1:], func(kv string) bool { return strings.HasPrefix(kv, "PORT=") }) {
		t.Fatalf("second: %+v %v", second.Ports, second.Env)
	}
	writeResultFile(dir, ExecResult{})
	third := ExecRequest{JobID: "three", ForwardPorts: []int{idle}}
	if assignPorts(&third); third.Ports[0].Port != idle {
		t.Fatalf("a finished job keeps its port: %+v", third.Ports)
	}
	none := ExecRequest{JobID: "four"}
	if assignPorts(&none); none.Env != nil || none.Ports != nil {
		t.Fatalf("a job that asks for nothing: %+v", none)
	}
}

func envWant(name string, port int) string { return name + "=" + strconv.Itoa(port) }

// A forward reaches the job's listeners and nothing else at that port.
func TestReachableAddresses(t *testing.T) {
	at := func(s string) listener { return listener{addr: netip.MustParseAddrPort(s)} }
	for name, c := range map[string]struct {
		own, others []listener
		want        string
	}{
		"loopback":              {own: []listener{at("127.0.0.1:80")}, want: "127.0.0.1:80"},
		"every address":         {own: []listener{at("0.0.0.0:80")}, want: "127.0.0.1:80"},
		"both families":         {own: []listener{at("[::]:80")}, want: "[::1]:80 127.0.0.1:80"},
		"one address":           {own: []listener{at("192.0.2.7:80")}, want: "192.0.2.7:80"},
		"another port":          {own: []listener{at("127.0.0.1:81")}, want: ""},
		"another's":             {others: []listener{at("127.0.0.1:80")}, want: ""},
		"another on loopback":   {own: []listener{at("0.0.0.0:80")}, others: []listener{at("127.0.0.1:80")}, want: ""},
		"another on every IPv4": {own: []listener{at("[::]:80")}, others: []listener{at("0.0.0.0:80")}, want: "[::1]:80"},
	} {
		var got []string
		for _, a := range reachable(c.own, c.others, 80) {
			got = append(got, a.String())
		}
		if strings.Join(got, " ") != c.want {
			t.Errorf("%s: %v, want %s", name, got, c.want)
		}
	}
}

func TestPortsOnlyOfNativeJobs(t *testing.T) {
	setTestHome(t)
	for id, req := range map[string]ExecRequest{
		"boxed": {SnapshotRef: "x", RepoID: "r", Container: &model.Container{}},
		"vm":    {SnapshotRef: "x", RepoID: "r", Features: []string{"windows-vm"}},
	} {
		req.JobID = id
		dir := JobRuntimeDir(id, 0)
		_ = os.MkdirAll(dir, 0o700)
		raw, _ := json.Marshal(req)
		_ = os.WriteFile(filepath.Join(dir, "req.json"), raw, 0o600)
		// The coordinator tells this refusal from others by these words.
		if _, err := jobPorts(id, 0); err == nil || !strings.Contains(err.Error(), "only the ports of native jobs") {
			t.Errorf("%s: %v", id, err)
		}
	}
	if _, err := jobPorts("nosuch", 0); err == nil {
		t.Error("a job that isn't here has ports")
	}
}

func setTestHome(t *testing.T) {
	home := t.TempDir()
	for _, k := range []string{"HOME", "LOCALAPPDATA", "USERPROFILE"} {
		t.Setenv(k, home)
	}
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("TAKT_CACHE_DIR", "")
}
