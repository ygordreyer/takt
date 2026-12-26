//go:build !windows

// Package e2e runs a fleet of real processes on this machine: a coordinator,
// workers with homes of their own and the takt command, all in temporary
// folders and on their own ports. Its tests break that fleet in every way
// Takt has to live through and look at what the jobs did.
package e2e

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"takt.now/takt/internal/coord"
	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/paths"
)

// coordEnv makes this test binary a coordinator: the real one, with the
// waits a person would sit through made short.
const coordEnv = "TAKT_E2E_COORDINATOR_LINK"

var taktBin string

func TestMain(m *testing.M) {
	paths.IgnoreSystemInstall()
	if addr := os.Getenv(coordEnv); addr != "" {
		runCoordinator(addr)
		return
	}
	dir, err := os.MkdirTemp("", "takt-e2e-bin-")
	if err != nil {
		panic(err)
	}
	taktBin = filepath.Join(dir, "takt")
	if runtime.GOOS != "windows" {
		if out, err := exec.Command("go", "build", "-o", taktBin, "takt.now/takt/cmd/takt").CombinedOutput(); err != nil {
			panic(err.Error() + "\n" + string(out))
		}
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// offlineWait is how long the fleet's coordinator waits for a machine that
// went away.
const offlineWait = 4 * time.Second

// offlineEnv is another such wait, for a coordinator that is away long
// enough for the machines to slow down their dialing.
const offlineEnv = "E2E_OFFLINE_WAIT"

// callerLeaseEnv is another coord.CallerLease.
const callerLeaseEnv = "E2E_CALLER_LEASE"

func runCoordinator(addr string) {
	coord.LinkReattachWait = offlineWait
	if d, err := time.ParseDuration(os.Getenv(offlineEnv)); err == nil {
		coord.LinkReattachWait = d
	}
	if d, err := time.ParseDuration(os.Getenv(callerLeaseEnv)); err == nil {
		coord.CallerLease = d
	}
	coord.LidStopWait = 3 * time.Second
	coord.RequeueStopWait = 8 * time.Second
	c, err := coord.New(coord.Config{StateDir: os.Getenv("TAKT_STATE_DIR"), ReapInterval: 2 * time.Second})
	if err != nil {
		panic(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	go func() {
		if err := c.ServeLink(ctx, addr); err != nil {
			fmt.Fprintln(os.Stderr, "link:", err)
		}
	}()
	if err := c.ServeUnix(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "socket:", err)
	}
	c.Close()
}

// machine is one worker, with a home of its own.
type machine struct {
	name, home string
	cmd        *exec.Cmd
	env        []string // more of its worker's environment
	bin        string   // another takt than the one under test
	standalone string   // the folder of a standalone worker
	join       []string // its first run's flags, until used
}

func (m *machine) jobsDir() string {
	if m.standalone != "" {
		return filepath.Join(m.standalone, "cache", "jobs")
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(m.home, "Library", "Caches", "takt", "jobs")
	}
	return filepath.Join(m.home, ".cache", "takt", "jobs")
}

// fleet is a running coordinator, its workers, and the counter their jobs
// increment.
type fleet struct {
	t        *testing.T
	dir      string
	linkAddr string
	coord    *exec.Cmd
	log      *os.File
	client   *coord.Client
	machines map[string]*machine
	repo     string
	envs     []string // set for every process of the fleet

	counter *httptest.Server
	mu      sync.Mutex
	hits    map[string]int
	order   []string // who hit, in order
}

func newFleet(t *testing.T, names ...string) *fleet {
	t.Helper()
	if runtime.GOOS != "darwin" && (runtime.GOOS != "linux" || os.Geteuid() == 0) {
		t.Skip("needs workers that run a checkout on the host: a Mac, or Linux as a plain user")
	}
	if testing.Short() {
		t.Skip("starts a fleet of processes")
	}
	base := "/tmp" // a socket's path is short
	dir, err := os.MkdirTemp(base, "tke")
	if err != nil {
		t.Fatal(err)
	}
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fleet{t: t, dir: dir, linkAddr: l.Addr().String(), machines: map[string]*machine{}, hits: map[string]int{}}
	_ = l.Close()
	t.Cleanup(f.close)
	// Another program on this computer may still call the port's last owner.
	ours := fmt.Sprintf("/%x/", time.Now().UnixNano())
	f.counter = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		who, ok := strings.CutPrefix(r.URL.Path, ours)
		if !ok {
			http.NotFound(w, r)
			return
		}
		f.mu.Lock()
		f.hits[who]++
		f.order = append(f.order, who)
		f.mu.Unlock()
		_, _ = io.WriteString(w, "ok\n")
	}))
	f.counter.URL += strings.TrimSuffix(ours, "/")
	if f.log, err = os.Create(filepath.Join(dir, "log")); err != nil {
		t.Fatal(err)
	}
	f.client = coord.NewClient(f.stateDir())
	f.repo = filepath.Join(dir, "repo")
	for _, args := range [][]string{{"init", "-q", f.repo}, {"-C", f.repo, "commit", "-q", "--allow-empty", "-m", "start"}} {
		c := exec.Command("git", args...)
		c.Env = append(f.env("client"), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	f.startCoordinator()
	for _, n := range names {
		f.addMachine(n)
	}
	return f
}

func (f *fleet) stateDir() string { return filepath.Join(f.dir, "state") }

// env is a process's environment with the home called name and nothing of
// this machine's own Takt.
func (f *fleet) env(name string, extra ...string) []string {
	home := filepath.Join(f.dir, name)
	_ = os.MkdirAll(filepath.Join(home, "tmp"), 0o755)
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "TAKT_") || strings.HasPrefix(k, "XDG_") || k == "HOME" || k == "TMPDIR" {
			continue
		}
		env = append(env, kv)
	}
	env = append(append(env, f.envs...), "HOME="+home, "TMPDIR="+filepath.Join(home, "tmp"), "TAKT_LINUX_NATIVE=1")
	return append(env, extra...)
}

func (f *fleet) start(cmd *exec.Cmd) {
	f.t.Helper()
	cmd.Stdout, cmd.Stderr = f.log, f.log
	if err := cmd.Start(); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fleet) startCoordinator() {
	f.t.Helper()
	f.coord = exec.Command(os.Args[0])
	f.coord.Env = f.env("coordinator", coordEnv+"="+f.linkAddr, "TAKT_STATE_DIR="+f.stateDir())
	f.start(f.coord)
	f.until("the coordinator answers", 60*time.Second, func() bool {
		_, err := f.client.Machines(context.Background())
		return err == nil
	})
}

// kill ends a process at once, as a crash does.
func kill(cmd *exec.Cmd) {
	if cmd != nil && cmd.Process != nil && cmd.ProcessState == nil {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	}
}

var (
	tokenRe = regexp.MustCompile(`tkj_[0-9a-f]+`)
	pinRe   = regexp.MustCompile(`sha256//[A-Za-z0-9+/=]+`)
)

func (f *fleet) addMachine(name string) {
	f.t.Helper()
	f.addWorker(&machine{name: name})
}

func (f *fleet) addWorker(m *machine) {
	f.t.Helper()
	name := m.name
	line, _, err := f.client.JoinCommand(context.Background(), coord.JoinOptions{})
	if err != nil {
		f.t.Fatal(err)
	}
	m.home = filepath.Join(f.dir, name)
	f.machines[name] = m
	cfg := link.WorkerConfig{URL: "https://" + f.linkAddr, Token: tokenRe.FindString(line.Sh), Pin: pinRe.FindString(line.Sh), Name: name}
	if m.standalone != "" {
		m.env = append(m.env, "TAKT_STANDALONE_DIR="+m.standalone)
		m.join = []string{"--url", cfg.URL, "--pin", cfg.Pin, "--token", cfg.Token, "--name", name}
	}
	raw, _ := json.Marshal(cfg)
	if err := os.MkdirAll(filepath.Dir(m.config()), 0o700); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(m.config(), raw, 0o600); err != nil {
		f.t.Fatal(err)
	}
	f.startWorker(name)
	// A laptop's jobs run behind everything else on it, which on a busy one
	// is not at all.
	f.must(f.takt("machine", "set", name, "--interactive", "off"))
}

func (m *machine) config() string {
	if m.standalone != "" {
		return filepath.Join(m.standalone, "config", "worker.json")
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(m.home, "Library", "Application Support", "takt", "worker.json")
	}
	return filepath.Join(m.home, ".config", "takt", "worker.json")
}

func (f *fleet) startWorker(name string) {
	f.t.Helper()
	m := f.machines[name]
	m.cmd = f.workerCmd(m)
	f.start(m.cmd)
	f.untilOnline(name)
}

func (f *fleet) workerCmd(m *machine) *exec.Cmd {
	bin, args := taktBin, []string{"worker", "serve"}
	if m.bin != "" {
		bin = m.bin
	}
	if m.standalone != "" {
		args = append([]string{"worker", "standalone", "--dir", m.standalone}, m.join...)
		m.join = nil
	}
	cmd := exec.Command(bin, args...)
	// How busy the computer that runs the tests is isn't what they test.
	cmd.Env = f.env(m.name, append([]string{"TAKT_TEST_CPU_SHARE=" + m.name + "=100"}, m.env...)...)
	return cmd
}

func (f *fleet) untilOnline(name string) {
	f.t.Helper()
	f.until(name+" is online", 120*time.Second, func() bool {
		m, ok := f.machine(name)
		return ok && m.Online && len(m.Features) > 0 && !m.Asleep()
	})
}

func (f *fleet) machine(name string) (model.Machine, bool) {
	ms, _ := f.client.Machines(context.Background())
	for _, m := range ms {
		if m.Name == name {
			return m, true
		}
	}
	return model.Machine{}, false
}

func (f *fleet) until(what string, within time.Duration, ok func() bool) {
	f.t.Helper()
	for end := time.Now().Add(within); !ok(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			f.t.Fatalf("timed out waiting until %s\n%s", what, f.tail())
		}
	}
}

func (f *fleet) tail() string {
	raw, _ := os.ReadFile(f.log.Name())
	if len(raw) > 6000 {
		raw = raw[len(raw)-6000:]
	}
	return string(raw)
}

func (f *fleet) count(job string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[job]
}

// hit is the shell command that counts one run of job.
func (f *fleet) hit(job string) string { return "curl -fsS -m 5 " + f.counter.URL + "/" + job }

// takt runs the takt command from the test's repository.
func (f *fleet) takt(args ...string) (stdout, stderr string, code int) {
	return f.run(f.env("client", "TAKT_STATE_DIR="+f.stateDir()), args...)
}

// taktAs runs it as someone at a machine does, with that machine's token.
func (f *fleet) taktAs(name string, args ...string) (stdout, stderr string, code int) {
	return f.run(f.env(name), args...)
}

func (f *fleet) run(env []string, args ...string) (stdout, stderr string, code int) {
	cmd := exec.Command(taktBin, args...)
	cmd.Dir, cmd.Env = f.repo, env
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	_ = cmd.Run()
	return out.String(), errb.String(), cmd.ProcessState.ExitCode()
}

func hostFeature() string {
	if runtime.GOOS == "darwin" {
		return "darwin"
	}
	return "linux-native"
}

// submit queues a job that runs command on some machine's host.
func (f *fleet) submit(command string, flags ...string) string {
	f.t.Helper()
	args := append([]string{"run", "--detach", "-q", "--cores", "1", "--isolation", "native", "--feature", hostFeature()}, flags...)
	out, errOut, code := f.takt(append(args, "--", "sh", "-c", command)...)
	if code != 0 {
		f.t.Fatalf("submit: exit %d: %s", code, errOut)
	}
	return strings.TrimSpace(out)
}

func (f *fleet) job(id string) model.Job {
	f.t.Helper()
	st, err := f.client.Status(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	for _, js := range [][]model.Job{st.Running, st.Queued, st.Recent} {
		for _, j := range js {
			if j.ID == id {
				return j
			}
		}
	}
	f.t.Fatalf("no job %s", id)
	return model.Job{}
}

func (f *fleet) wait(id string) model.Job {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Second)
	defer cancel()
	j, err := f.client.Wait(ctx, id)
	if err != nil {
		j := f.job(id)
		f.t.Fatalf("wait %s: %v (%s on %q: %s)\n%s", id, err, j.State, j.Machine, j.Reason, f.tail())
	}
	return j
}

// workerPost sends what a machine's worker would report, as that worker.
func (f *fleet) workerPost(name, path, body string) {
	f.t.Helper()
	var cfg link.WorkerConfig
	raw, _ := os.ReadFile(f.machines[name].config())
	if err := json.Unmarshal(raw, &cfg); err != nil {
		f.t.Fatal(err)
	}
	req, _ := http.NewRequest("POST", "https://"+f.linkAddr+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	c := http.Client{Timeout: 60 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	resp, err := c.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(resp.Body)
		f.t.Fatalf("%s: %s %s", path, resp.Status, msg)
	}
}

func (m *machine) runnerPID(job string, attempt int) int {
	raw, _ := os.ReadFile(filepath.Join(m.jobsDir(), fmt.Sprintf("%s-r%d", job, attempt), "pid"))
	pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	return pid
}

func (f *fleet) close() {
	for _, m := range f.machines {
		kill(m.cmd)
	}
	kill(f.coord)
	// Jobs outlive their worker: end the ones left, each its own group.
	for _, m := range f.machines {
		pids, _ := filepath.Glob(filepath.Join(m.jobsDir(), "*", "pid"))
		for _, p := range pids {
			raw, _ := os.ReadFile(p)
			if pid, _ := strconv.Atoi(strings.TrimSpace(string(raw))); pid > 1 {
				if out, err := exec.Command("ps", "-o", "command=", "-p", strconv.Itoa(pid)).Output(); err == nil && strings.Contains(string(out), f.dir) {
					_ = exec.Command("pkill", "-KILL", "-P", strconv.Itoa(pid)).Run()
					_ = syscall.Kill(pid, syscall.SIGKILL)
				}
			}
		}
	}
	if f.counter != nil {
		f.counter.Close()
	}
	if f.log != nil {
		if f.t.Failed() {
			f.t.Logf("the fleet's log:\n%s", f.tail())
		}
		_ = f.log.Close()
	}
	_ = os.RemoveAll(f.dir)
}

func trim(s string) string { return strings.TrimSpace(s) }

// restartWorker and restartCoordinator start a killed process without
// waiting for it, for a test that goes on breaking things.
func (f *fleet) restartWorker(name string) {
	m := f.machines[name]
	m.cmd = f.workerCmd(m)
	m.cmd.Stdout, m.cmd.Stderr = f.log, f.log
	_ = m.cmd.Start()
}

func (f *fleet) restartCoordinator() {
	f.coord = exec.Command(os.Args[0])
	f.coord.Env = f.env("coordinator", coordEnv+"="+f.linkAddr, "TAKT_STATE_DIR="+f.stateDir())
	f.coord.Stdout, f.coord.Stderr = f.log, f.log
	_ = f.coord.Start()
}
