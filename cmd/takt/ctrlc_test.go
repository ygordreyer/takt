//go:build !windows

package main

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/coord"
	"takt.now/takt/internal/model"
)

// Ctrl+C in a takt run tells the coordinator, which then says "you stopped
// it (Ctrl+C)": takt status said "orphan: submitter pid 8688 exited". The
// takt run exits 130.
func TestCtrlCStopsTheJobItsTaktRunWaitsFor(t *testing.T) {
	if dir := os.Getenv("TAKT_CTRLC_STATE"); dir != "" {
		stop := cancelOnSignal(dir, model.Job{ID: "job-1"}, nil)
		defer stop()
		fmt.Println("ready")
		time.Sleep(20 * time.Second)
		os.Exit(0)
	}
	dir, err := os.MkdirTemp("", "takt") // short: a Unix socket's path is
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	ln, err := net.Listen("unix", coord.SocketPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan string, 1)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Method + " " + r.URL.RequestURI()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"cancelled"}`))
	})}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	cmd := exec.Command(os.Args[0], "-test.run=^TestCtrlCStopsTheJobItsTaktRunWaitsFor$")
	cmd.Env = append(os.Environ(), "TAKT_CTRLC_STATE="+dir)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(stdout)
	for sc.Scan() && sc.Text() != "ready" {
	}
	_ = cmd.Process.Signal(os.Interrupt)
	err = cmd.Wait()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != exitInterrupted {
		t.Fatalf("exit: %v\n%s", err, stderr.String())
	}
	select {
	case req := <-got:
		if req != "POST /jobs/job-1/cancel?why=interrupted" {
			t.Errorf("request %q", req)
		}
	default:
		t.Fatal("the coordinator heard nothing")
	}
	if !strings.Contains(stderr.String(), "takt: stopped job-1 (Ctrl+C)") {
		t.Errorf("stderr %q", stderr.String())
	}
}
