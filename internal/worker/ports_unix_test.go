//go:build !windows

package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestPortHelperProcess is no test: it is the job TestJobPorts looks at.
// "runner" starts "serve" below it, as a job's shell does; "daemon" leaves
// the runner's process tree and keeps only its environment.
func TestPortHelperProcess(t *testing.T) {
	role := os.Getenv("TAKT_TEST_PORT_ROLE")
	if role == "" {
		t.Skip("run by TestJobPorts")
	}
	start := func(role string, own bool) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestPortHelperProcess$")
		cmd.Env = append(os.Environ(), "TAKT_TEST_PORT_ROLE="+role)
		cmd.Stdout = os.Stdout
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: own}
		if err := cmd.Start(); err != nil {
			fmt.Println("error", err)
		}
	}
	switch role {
	case "runner":
		start("serve", false)
		start("fork", true)
	case "fork":
		start("daemon", true)
		os.Exit(0)
	default:
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			fmt.Println("error", err)
			return
		}
		fmt.Println(role, ln.Addr().(*net.TCPAddr).Port, os.Getpid())
	}
	time.Sleep(60 * time.Second)
}

// The ports of a job are those its processes listen on, a daemon's
// included, and not this test's own.
func TestJobPorts(t *testing.T) {
	setTestHome(t)
	foreign := listenPort(t, "127.0.0.1:0")
	const job = "20991231-000000-0000f00d"
	dir := JobRuntimeDir(job, 0)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(ExecRequest{JobID: job})
	_ = os.WriteFile(filepath.Join(dir, "req.json"), raw, 0o600)
	cmd := exec.Command(os.Args[0], "-test.run=^TestPortHelperProcess$")
	cmd.Env = append(os.Environ(), "TAKT_TEST_PORT_ROLE=runner", "TAKT_JOB_ID="+sanitizeUnit(job))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); _ = cmd.Wait() })
	if err := os.WriteFile(filepath.Join(dir, "pid"), []byte(strconv.Itoa(cmd.Process.Pid)), 0o600); err != nil {
		t.Fatal(err)
	}
	want := map[int]string{}
	for lines := bufio.NewScanner(out); len(want) < 2 && lines.Scan(); {
		f := strings.Fields(lines.Text())
		if len(f) != 3 {
			t.Fatal(lines.Text())
		}
		port, _ := strconv.Atoi(f[1])
		pid, _ := strconv.Atoi(f[2])
		want[port] = f[0]
		t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	}
	ports, err := jobPorts(job, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range ports {
		if want[p.Port] == "" {
			t.Errorf("port %d isn't the job's", p.Port)
		}
		delete(want, p.Port)
		conn, err := dialJobPort(context.Background(), job, 0, p.Port)
		if err != nil {
			t.Errorf("dial %d: %v", p.Port, err)
			continue
		}
		conn.Close()
	}
	if len(want) > 0 {
		t.Errorf("not found: %v", want)
	}
	if _, err := dialJobPort(context.Background(), job, 0, foreign); err == nil || !strings.Contains(err.Error(), "doesn't listen") {
		t.Errorf("a port that isn't the job's: %v", err)
	}
}
