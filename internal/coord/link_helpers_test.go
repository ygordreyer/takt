package coord

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

// serveLink starts c's link listener on a loopback port, once, and returns
// the port.
func serveLink(t *testing.T, c *Coordinator) string {
	t.Helper()
	c.mu.Lock()
	port := c.linkPort
	c.mu.Unlock()
	if port != "" {
		return port
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = c.ServeLink(ctx, "127.0.0.1:0") }()
	for i := 0; port == "" && i < 400; i++ {
		time.Sleep(5 * time.Millisecond)
		c.mu.Lock()
		port = c.linkPort
		c.mu.Unlock()
	}
	if port == "" {
		t.Fatal("the link port never came up")
	}
	return port
}

// linkWorker joins a worker named name to c, in this process, the way the
// worker service does: it dials c's link and answers its calls, running
// jobs on this machine. own makes it the coordinator's own machine, as
// takt setup joins it.
func linkWorker(t *testing.T, c *Coordinator, name string, own bool) {
	t.Helper()
	linkWorkerCalls(t, c, name, own, testWorkerCalls(name))
}

// linkWorkerCalls is linkWorker with the worker answering calls. It
// returns what drops the worker's link for good, as a machine that went
// away does.
func linkWorkerCalls(t *testing.T, c *Coordinator, name string, own bool, calls map[string]link.Command) context.CancelFunc {
	t.Helper()
	port := serveLink(t, c)
	// The same machine each time a test links it again (after a coordinator
	// restart, say), where a real worker dials with the token it has: its
	// token here may take the name it already holds.
	mint := func() (string, error) { return c.tokens.mintToken(joinToken{For: name, Takeover: true}) }
	if own {
		mint = c.tokens.mintCoordinator
	}
	tok, err := mint()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cfg := link.WorkerConfig{URL: "https://127.0.0.1:" + port, Token: tok, Pin: c.linkPin, Name: name}
	hello := link.Hello{Machine: name, Version: model.BuildVersion, OS: runtime.GOOS, Arch: runtime.GOARCH}
	go func() { _ = link.Serve(ctx, cfg, hello, link.Handler(calls), func(string, ...any) {}) }()
	for i := 0; i < 2000; i++ {
		if m, ok, _ := c.store.GetMachine(name); ok && m.Online && c.hub.Connected(name) {
			return cancel
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("%s never came online", name)
	return cancel
}

// socketDir is a state directory for a test that serves the coordinator's
// socket: Windows caps a socket's path at 108 bytes, which t.TempDir's
// long names pass.
func socketDir(t *testing.T) string {
	dir, err := os.MkdirTemp("", "takt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// hostJobs skips a test whose jobs run in place on this machine's worker,
// as POSIX shell, where a worker doesn't run them so: a Mac runs jobs in
// VMs, and Windows runs them with cmd.exe.
func hostJobs(t *testing.T) {
	switch runtime.GOOS {
	case "darwin":
		t.Skip("its jobs run on the host; a Mac's worker runs jobs in VMs")
	case "windows":
		t.Skip("its jobs are POSIX shell; a Windows worker runs them with cmd.exe")
	}
}

// setHome points this process's home (and on Windows its AppData) at dir.
func setHome(t *testing.T, dir string) {
	t.Setenv("HOME", dir)
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", dir)
		t.Setenv("APPDATA", filepath.Join(dir, "AppData", "Roaming"))
		t.Setenv("LOCALAPPDATA", filepath.Join(dir, "AppData", "Local"))
	}
}

func waitFor(t *testing.T, what string, within time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// testWorkerCalls are a worker's calls that run and look at jobs. The rest
// change the machine itself (its settings, Interactive mode, sleep, VMs,
// its takt build): the machine running the tests isn't a test's to change,
// so a test worker answers them without doing anything.
func testWorkerCalls(name string) map[string]link.Command {
	jobs := map[string]bool{"probe": true, "labelled": true, "start": true, "start-asking": true, "start-state": true, "permit": true, "tools": true, "attach": true, "stop": true, "reap": true,
		"receive-bundle": true, "collect-artifacts": true, "mirror-haves": true, "receive-snapshot": true}
	calls := worker.Calls(name)
	for k := range calls {
		if !jobs[k] {
			calls[k] = func(context.Context, []string, io.Reader, io.Writer) (any, error) { return nil, nil }
		}
	}
	return calls
}

func TestServeLinkWaitsForItsAddress(t *testing.T) {
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.ServeLink(t.Context(), "127.0.0.1:invalid:port"); err == nil {
		t.Fatal("accepted a malformed address")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	tries := 0
	first := make(chan struct{}, 1)
	listen := func(network, addr string) (net.Listener, error) {
		tries++
		if tries == 1 {
			first <- struct{}{}
			return nil, &net.OpError{Op: "listen", Err: syscall.EADDRNOTAVAIL}
		}
		return net.Listen(network, addr)
	}
	go func() { done <- c.serveLink(ctx, "127.0.0.1:0", listen) }()
	waitFor(t, "the worker listener to retry", 7*time.Second, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.linkPort != ""
	})
	<-first
	linkWorker(t, c, "late-box", false)
	cancel()
	if err := <-done; err != nil || tries != 2 {
		t.Fatalf("listener ended after %d calls: %v", tries, err)
	}
	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	tries = 0
	go func() { done <- c.serveLink(ctx, "127.0.0.1:0", listen) }()
	<-first
	cancel()
	select {
	case err := <-done:
		if err != nil || tries != 1 {
			t.Fatalf("cancelled retry: %d calls, %v", tries, err)
		}
	case <-time.After(time.Second):
		t.Fatal("listener outlived cancellation")
	}
}
