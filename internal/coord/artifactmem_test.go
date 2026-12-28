package coord

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/rand"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"runtime/metrics"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

// writeBigResult writes a gzipped tar with one file of size bytes that
// doesn't compress, as a build or a video is, and holds none of it.
func writeBigResult(out io.Writer, name string, size int64) error {
	chunk := make([]byte, 1<<20)
	_, _ = rand.Read(chunk)
	gz, err := gzip.NewWriterLevel(out, gzip.NoCompression)
	if err != nil {
		return err
	}
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: size, Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	for left := size; left > 0; left -= int64(len(chunk)) {
		if _, err := tw.Write(chunk); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

// peakHeap is the most the heap grew by while fn ran.
func peakHeap(fn func()) uint64 {
	heap := func() uint64 {
		s := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
		metrics.Read(s)
		return s[0].Value.Uint64()
	}
	runtime.GC()
	before, peak := heap(), uint64(0)
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			peak = max(peak, heap())
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
			}
		}
	}()
	fn()
	close(stop)
	<-stopped
	return peak - min(peak, before)
}

// A job's result passes through the coordinator without a stay in its
// memory, whoever writes it into the checkout and whoever shares it: a
// coordinator that held gigabytes would take that room from jobs.
func TestABigResultStaysOutOfTheCoordinatorsMemory(t *testing.T) {
	const limit = 32 << 20
	for _, tc := range []struct {
		name, subdir string
		keep         bool
		size         int64
	}{
		{name: "written by the coordinator", size: 300 << 20},
		{name: "kept for its client", keep: true, size: 300 << 20},
		{name: "from a subdirectory", subdir: "app", size: 100 << 20}, // compressed again
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := New(Config{StateDir: socketDir(t)})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			c.alwaysKeepArtifacts = tc.keep
			calls := testWorkerCalls("workstation")
			calls["collect-artifacts"] = func(_ context.Context, _ []string, _ io.Reader, out io.Writer) (any, error) {
				return nil, writeBigResult(out, filepath.ToSlash(filepath.Join(tc.subdir, "out", "result.bin")), tc.size)
			}
			linkWorkerCalls(t, c, "workstation", true, calls)
			m, _, _ := c.store.GetMachine("workstation")

			j := model.Job{ID: "20261202-000000-00aa2415", RepoID: "r", SnapshotRef: "refs/takt/snap-1", State: model.StateRunning, Machine: m.Name,
				WorkDir: t.TempDir(), WorkSubdir: tc.subdir, Artifacts: []string{"out/*"}, Needs: model.Needs{Cores: 1}, StartedAt: time.Now()}
			attached := j
			attached.ID, attached.AttachedTo, attached.WorkDir = "20261202-000001-00bb2415", j.ID, t.TempDir()
			for _, j := range []model.Job{j, attached} {
				if err := c.store.SaveJob(j); err != nil {
					t.Fatal(err)
				}
			}

			peak := peakHeap(func() {
				c.completeJobExecution(context.Background(), j, m, worker.ExecResult{}, 0, io.Discard)
			})
			t.Logf("the heap grew by %d MB for a result of %d MB", peak>>20, tc.size>>20)
			if peak > limit {
				t.Errorf("the heap grew by %d MB for a result of %d MB", peak>>20, tc.size>>20)
			}

			incoming := 0
			entries, _ := os.ReadDir(filepath.Join(c.stateDir, "artifacts"))
			for _, e := range entries {
				if filepath.Ext(e.Name()) != ".gz" {
					incoming++
				}
			}
			if incoming != 0 {
				t.Errorf("%d files left behind: %v", incoming, entries)
			}
			for _, j := range []model.Job{j, attached} {
				if got, _, _ := c.store.GetJob(j.ID); got.State != model.StateDone {
					t.Fatalf("%s is %s: %s", j.ID, got.State, got.Reason)
				}
				if tc.keep {
					f, err := os.Open(c.artifactPath(j.ID))
					if err != nil {
						t.Fatal(err)
					}
					names, err := writeArtifactsFrom(j.WorkDir, f)
					f.Close()
					if err != nil || len(names) != 1 {
						t.Fatalf("%s's kept artifacts: %q %v", j.ID, names, err)
					}
				}
				if st, err := os.Stat(filepath.Join(j.WorkDir, "out", "result.bin")); err != nil || st.Size() != tc.size {
					t.Errorf("%s's result didn't come back whole: %v %v", j.ID, st, err)
				}
			}
		})
	}
}
