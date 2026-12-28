package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"takt.now/takt/internal/coord"
	"takt.now/takt/internal/model"
)

// TestMain runs takt's own main when a test starts this test binary as
// takt (runTakt), so tests can run whole commands.
func TestMain(m *testing.M) {
	if args := os.Getenv("TAKT_TEST_MAIN_ARGS"); args != "" {
		var a []string
		if err := json.Unmarshal([]byte(args), &a); err != nil {
			panic(err)
		}
		os.Args = append([]string{"takt"}, a...)
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// fakeCoordinator listens where takt looks for the coordinator under
// stateDir and counts the requests it gets, answering each with 500.
func fakeCoordinator(t *testing.T, stateDir string) *atomic.Int32 {
	t.Helper()
	sock := coord.SocketPath(stateDir)
	if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var n atomic.Int32
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		t.Logf("request: %s %s", r.Method, r.URL.Path)
		http.Error(w, "the fake coordinator refuses everything", 500)
	})}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	return &n
}

// runTakt runs takt with args, with its state in stateDir and its home in
// a directory of its own, and returns its output and exit code.
func runTakt(t *testing.T, stateDir string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	a, _ := json.Marshal(args)
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	home := t.TempDir()
	cmd.Env = append(os.Environ(), "TAKT_TEST_MAIN_ARGS="+string(a), "TAKT_STATE_DIR="+stateDir,
		"HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"), "XDG_STATE_HOME="+filepath.Join(home, ".state"),
		"XDG_CACHE_HOME="+filepath.Join(home, ".cache"), "TAKT_SESSION=", "TAKT_JOB_ID=")
	cmd.Dir = home
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		code = exit.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return out.String(), errOut.String(), code
}

// shortStateDir is a state directory whose socket path fits a Unix
// socket's length limit.
func shortStateDir(t *testing.T) string {
	dir, err := os.MkdirTemp("", "th")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// Help never acts: every command, with -h, --help or as takt help
// COMMAND, prints its help, exits 0 and sends the coordinator nothing.
func TestHelpNeverActs(t *testing.T) {
	stateDir := shortStateDir(t)
	requests := fakeCoordinator(t, stateDir)
	for _, c := range commands {
		name := strings.Fields(c.name)
		cases := [][]string{
			append(append([]string{}, name...), "-h"),
			append(append([]string{}, name...), "--help"),
			append([]string{"help"}, name...),
		}
		if !c.passthrough && c.name != "help" { // takt help NAME names a command
			// After an argument too: takt wait ID --help prints help.
			cases = append(cases, append(append([]string{}, name...), "20261203-142210-8c1f3a2e", "--help"),
				append(append([]string{}, name...), "build-box", "-h"))
		}
		for _, args := range cases {
			before := requests.Load()
			out, errOut, code := runTakt(t, stateDir, args...)
			if code != 0 || !strings.HasPrefix(out, c.about) || !strings.Contains(out, "Global options:") {
				t.Errorf("takt %s: exit %d\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), code, out, errOut)
			}
			if got := requests.Load() - before; got != 0 {
				t.Errorf("takt %s sent the coordinator %d request(s)", strings.Join(args, " "), got)
			}
		}
	}
	// Positional help flags after an argument, and the machine name a
	// command would act on.
	for _, args := range [][]string{{"wake", "build-box", "-h"}, {"machine", "set", "build-box", "--jobs", "off", "-h"}, {"approve", "K7P-4QX", "--help"}, {"cancel", "-help"}} {
		before := requests.Load()
		if _, errOut, code := runTakt(t, stateDir, args...); code != 0 || requests.Load() != before {
			t.Errorf("takt %s: exit %d, %d request(s)\n%s", strings.Join(args, " "), code, requests.Load()-before, errOut)
		}
	}
}

// A help flag after takt run's -- belongs to the command it runs.
func TestHelpAskedStopsAtTheCommand(t *testing.T) {
	run, _ := lookupCommand([]string{"run"})
	for _, args := range [][]string{{"--", "ls", "-h"}, {"ls", "-h"}} {
		if helpAsked(run, args) {
			t.Errorf("run %q asks for help", args)
		}
	}
	if !helpAsked(run, []string{"--detach", "-h"}) {
		t.Error("run --detach -h doesn't ask for help")
	}
	wake, _ := lookupCommand([]string{"wake"})
	if !helpAsked(wake, []string{"box", "--help"}) {
		t.Error("wake box --help doesn't ask for help")
	}
}

// Each command's help lists every flag it parses, in a group, and names
// none it doesn't: the help comes from the flags themselves.
func TestHelpOptionsMatchFlags(t *testing.T) {
	for _, c := range commands {
		if c.flags == nil {
			if len(c.options) > 0 {
				t.Errorf("%s: options without flags", c.name)
			}
			continue
		}
		fs := newFlags(c.name)
		c.flags(fs)
		listed := map[string]bool{}
		for _, g := range c.options {
			for _, e := range g.flags {
				name, _, _ := strings.Cut(e, " ")
				if fs.Lookup(name) == nil {
					t.Errorf("%s: its help lists --%s, which it doesn't parse", c.name, name)
				}
				listed[name] = true
			}
		}
		for _, n := range c.internal {
			listed[n] = true
		}
		fs.VisitAll(func(f *flag.Flag) {
			if !listed[f.Name] && c.name != "submit" {
				t.Errorf("%s: --%s is in no option group and not internal", c.name, f.Name)
			}
		})
	}
}

// The help of takt run hides Takt's internal flags and shows -- flags.
func TestRunHelpShape(t *testing.T) {
	c, _ := lookupCommand([]string{"run"})
	var b strings.Builder
	writeHelp(&b, c)
	out := b.String()
	for _, want := range []string{"Examples:", "Usage:", "What the job needs:", "  --mem SIZE", "  --detach"} {
		if !strings.Contains(out, want) {
			t.Errorf("lacks %q:\n%s", want, out)
		}
	}
	for _, not := range []string{"--canary", "--from-hook", "--machine", "Usage of", "\n  -mem"} {
		if strings.Contains(out, not) {
			t.Errorf("shows %q:\n%s", not, out)
		}
	}
	for _, line := range strings.Split(out, "\n") {
		if len(line) > 80 {
			t.Errorf("line longer than 80: %q", line)
		}
	}
}

// takt help lists what people type, and keeps plumbing and older names
// for --all.
func TestTopHelp(t *testing.T) {
	var b strings.Builder
	writeTopHelp(&b, false)
	out := b.String()
	for _, want := range []string{"Jobs:", "  run ", "  doctor ", "takt help COMMAND"} {
		if !strings.Contains(out, want) {
			t.Errorf("lacks %q:\n%s", want, out)
		}
	}
	for _, not := range []string{"config", "install-wizard", "stop-using", "  worker"} {
		if strings.Contains(out, not) {
			t.Errorf("lists %q:\n%s", not, out)
		}
	}
	b.Reset()
	writeTopHelp(&b, true)
	if !strings.Contains(b.String(), "  config ") {
		t.Errorf("--all lacks config:\n%s", b.String())
	}
}

func TestUnknownCommand(t *testing.T) {
	for typo, want := range map[string]string{"stauts": "status", "stat": "status", "doctr": "doctor", "logz": "logs", "xyzzy": ""} {
		if got := suggest(typo); got != want {
			t.Errorf("suggest(%q) = %q, want %q", typo, got, want)
		}
	}
	stateDir := shortStateDir(t)
	_, errOut, code := runTakt(t, stateDir, "stauts")
	if code != exitUsage || errOut != "takt: there's no command \"stauts\". Did you mean takt status?\nRun takt help for every command.\n" {
		t.Errorf("exit %d:\n%s", code, errOut)
	}
}

// Errors say what's wrong in plain words, with the exit code the docs
// give, and keep the coordinator's call for -v.
func TestErrorsInPlainWords(t *testing.T) {
	stateDir := shortStateDir(t)
	srvDir := stateDir
	sock := coord.SocketPath(srvDir)
	_ = os.MkdirAll(filepath.Dir(sock), 0o700)
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/machines" && r.Method == "GET":
			_ = json.NewEncoder(w).Encode([]model.Machine{{Name: "vps-1"}, {Name: "build-box"}})
		case strings.HasPrefix(r.URL.Path, "/machines/"):
			http.Error(w, `no machine named "gpu-box"`, 500)
		case strings.HasPrefix(r.URL.Path, "/jobs/"):
			http.Error(w, "job nope not found", 500)
		case strings.HasPrefix(r.URL.Path, "/pairs/"):
			http.Error(w, "no machine is waiting to join with code K7P (takt approve lists them)", 500)
		default:
			http.Error(w, "no", 500)
		}
	})}
	go srv.Serve(l)
	defer srv.Close()

	for _, tc := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"wake", "gpu-box"}, exitNotFound, `takt: there's no machine called "gpu-box". Your machines: build-box, vps-1.`},
		{[]string{"wait", "nope"}, exitNotFound, "takt: there's no job nope. takt status lists your recent jobs."},
		{[]string{"cancel", "nope"}, exitNotFound, "takt: there's no job nope."},
		{[]string{"approve", "K7P"}, exitNotFound, "takt: no machine is waiting to join with code K7P. takt approve lists the codes waiting."},
		{[]string{"wake"}, exitUsage, "takt wake: name the machine to wake"},
		{[]string{"status", "--bogus"}, exitUsage, "takt status: there's no option --bogus"},
	} {
		_, errOut, code := runTakt(t, stateDir, tc.args...)
		if code != tc.code || !strings.Contains(errOut, tc.want) || strings.Contains(errOut, "coordinator GET") || strings.Contains(errOut, "coordinator POST") {
			t.Errorf("takt %s: exit %d (want %d)\n%s", strings.Join(tc.args, " "), code, tc.code, errOut)
		}
	}
	// -v keeps the coordinator's own words.
	_, errOut, _ := runTakt(t, stateDir, "-v", "wait", "nope")
	if !strings.Contains(errOut, "details: coordinator GET /jobs/nope/wait") {
		t.Errorf("-v:\n%s", errOut)
	}

	// No coordinator at all: exit 4.
	empty := shortStateDir(t)
	_, errOut, code := runTakt(t, empty, "status")
	if code != exitUnreachable || !strings.HasPrefix(errOut, "takt: can't reach the coordinator.") {
		t.Errorf("unreachable: exit %d\n%s", code, errOut)
	}
}

func TestJobOutcome(t *testing.T) {
	for _, tc := range []struct {
		j    model.Job
		want string
	}{
		{model.Job{State: model.StateDone}, "passed"},
		{model.Job{State: model.StateFailed, ExitCode: 2}, "failed"},
		{model.Job{State: model.StateFailed, ExitCode: 124, WasteCause: "timeout"}, "timeout"},
		{model.Job{State: model.StateCancelled, WasteCause: "fail_fast"}, "cancelled"},
		{model.Job{State: model.StateLost}, "infra"},
		{model.Job{State: model.StateFailed, WasteCause: "infra"}, "infra"},
	} {
		if got := jobOutcome(tc.j); got != tc.want {
			t.Errorf("%+v: %s, want %s", tc.j, got, tc.want)
		}
	}
}

// Piped, takt version prints only its version: older workers check a
// fetched build that way.
func TestVersionPipedIsBare(t *testing.T) {
	out, _, code := runTakt(t, shortStateDir(t), "version")
	if code != 0 || out != model.BuildVersion+"\n" {
		t.Errorf("exit %d: %q", code, out)
	}
	out, _, _ = runTakt(t, shortStateDir(t), "--version")
	if out != model.BuildVersion+"\n" {
		t.Errorf("--version: %q", out)
	}
	out, _, _ = runTakt(t, shortStateDir(t), "version", "--json")
	var info versionInfo
	if err := json.Unmarshal([]byte(out), &info); err != nil || info.Version != model.BuildVersion || info.Coordinator != nil || info.Unreachable == "" {
		t.Errorf("--json: %v %+v\n%s", err, info, out)
	}
}

// The CLI reference in the docs is takt help --reference, so it can't
// drift from the help. TAKT_UPDATE_REFERENCE=1 writes it.
func TestCLIReferenceIsCurrent(t *testing.T) {
	var b strings.Builder
	writeReference(&b)
	path := filepath.Join("..", "..", "docs", "_reference", "cli.md")
	if os.Getenv("TAKT_UPDATE_REFERENCE") == "1" {
		if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != b.String() {
		t.Errorf("docs/_reference/cli.md is out of date: run go run ./cmd/takt help --reference > docs/_reference/cli.md")
	}
	for _, not := range []string{"config migrate", "--canary", "as before", "—"} {
		if strings.Contains(b.String(), not) {
			t.Errorf("the reference shows %q", not)
		}
	}
}

// An older coordinator without a route answers 404: that says to update,
// never that there's no such machine.
func TestASkewIsNotAMissingMachine(t *testing.T) {
	skew := &coord.SkewError{Client: "2", Coordinator: "1", What: "POST /machines/{name}/drain",
		Refused: &coord.RefusedError{Method: "POST", Path: "/machines/gpubox/drain", Status: 404, Msg: "404 page not found"}}
	if isNotFound(skew) {
		t.Fatal("a version skew read as a missing machine")
	}
	if err := machineErr("gpubox", skew); err != skew {
		t.Fatalf("machineErr replaced a skew with %v", err)
	}
}

// takt cancel --if-queued answers with its exit code: cancelled, left
// alone, or nobody knows.
func TestCancelIfQueuedSaysWhatBecameOfTheJob(t *testing.T) {
	stateDir := shortStateDir(t)
	sock := coord.SocketPath(stateDir)
	_ = os.MkdirAll(filepath.Dir(sock), 0o700)
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var cancelled atomic.Bool
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, what, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/jobs/"), "/")
		switch {
		case what == "cancel" || r.URL.RawQuery != "":
			cancelled.Store(true)
		case what == "withdraw" && id == "nope":
			http.Error(w, "job nope not found", 500)
		case what == "withdraw" && id == "broken":
			http.Error(w, "disk I/O error", 500)
		case what == "withdraw":
			_ = json.NewEncoder(w).Encode(coord.WithdrawResult{Outcome: id})
		}
	})}
	go srv.Serve(l)
	defer srv.Close()

	for _, tc := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"--if-queued", coord.WithdrawnNow}, exitOK, "won't run"},
		{[]string{"--if-queued", coord.WithdrawStarted}, model.ExitJobInterrupted, "a machine has it already"},
		{[]string{"--if-queued", coord.WithdrawEnded}, model.ExitJobInterrupted, "it was over already"},
		{[]string{"--if-queued", "nope"}, exitNotFound, "there's no job nope"},
		{[]string{"--if-queued", "broken"}, exitFailed, "disk I/O error"},
		{[]string{"--if-queued"}, exitUsage, "give the job's ID"},
		{[]string{"withdrawn", "--if-queued"}, exitUsage, "give the job's ID"},
		{[]string{"--if-waiting", "withdrawn"}, exitUsage, "there's no option --if-waiting"},
	} {
		out, errOut, code := runTakt(t, stateDir, append([]string{"cancel"}, tc.args...)...)
		if code != tc.code || !strings.Contains(out+errOut, tc.want) {
			t.Errorf("takt cancel %s: exit %d (want %d)\n%s%s", strings.Join(tc.args, " "), code, tc.code, out, errOut)
		}
	}
	if cancelled.Load() {
		t.Error("a job was cancelled whatever its state")
	}

	// Nobody answers: never the code that says it was left alone.
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	left, err := cancelQueued(ctx, coord.NewClient(shortStateDir(t)), "x")
	if err == nil || left != "" {
		t.Fatalf("left %q, %v", left, err)
	}
	if msg, code := explain(err); code != exitUnreachable || !strings.Contains(msg, "may still run") {
		t.Errorf("no answer: exit %d, %s", code, msg)
	}
}
