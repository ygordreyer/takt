package worker

import (
	"context"
	"fmt"
	"io"
	"os"
	"testing"
	"time"

	"takt.now/takt/internal/winjob"
)

func TestNativeWindowsJobObjectReportsMemory(t *testing.T) {
	if _, err := winjob.ProcessWorkingSet(uint32(os.Getpid())); err != nil {
		t.Skipf("Windows cannot report private working sets: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	name := jobObjectName(fmt.Sprintf("test-native-usage-%d", os.Getpid()), 0)
	dir := t.TempDir()
	done := make(chan ExecResult, 1)
	go func() {
		done <- runCapped(ctx, nil, name, "ping -n 15 127.0.0.1 >nul", dir, nil, memBounds{}, false, nil, io.Discard)
	}()
	defer func() {
		cancel()
		if done != nil {
			<-done
		}
	}()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case result := <-done:
			done = nil
			t.Fatalf("the job ended before it could be measured: %+v", result)
		case <-ctx.Done():
			t.Fatal("no memory reading from the native job")
		case <-tick.C:
			if memory, cpu := readNativeJobObject(name); memory > 0 && cpu >= 0 {
				return
			}
		}
	}
}
