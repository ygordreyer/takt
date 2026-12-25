package worker

import (
	"os"
	"slices"
	"testing"
)

func TestListenersSeeThisProcess(t *testing.T) {
	port := listenPort(t, "127.0.0.1:0")
	all, err := listeners()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(all, func(l listener) bool {
		return int(l.addr.Port()) == port && l.addr.Addr().IsLoopback() && l.pid == os.Getpid()
	}) {
		t.Fatalf("port %d of pid %d isn't among %v", port, os.Getpid(), all)
	}
}
