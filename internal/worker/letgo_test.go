package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"takt.now/takt/internal/filelock"
	"takt.now/takt/internal/model"
)

// letGoFixture is a worker's cache dir with finished jobs in it.
type letGoFixture struct {
	t *testing.T
	e *tidyEnv
}

func newLetGoFixture(t *testing.T, freeGB uint64) *letGoFixture {
	d := fakeDisk(freeGB*gb, 100*gb, 0)
	return &letGoFixture{t, &tidyEnv{now: time.Now(), root: t.TempDir(), jobs: t.TempDir(), cacheDisk: d}}
}

func (f *letGoFixture) write(path, what string, age time.Duration) string {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(what), 0o600); err != nil {
		f.t.Fatal(err)
	}
	ts := f.e.now.Add(-age)
	_ = os.Chtimes(path, ts, ts)
	_ = os.Chtimes(filepath.Dir(path), ts, ts)
	return path
}

func fixtureJob(n int) string { return fmt.Sprintf("20261225-100000-%08x", n) }

// job is one that ended age ago; its checkout is returned.
func (f *letGoFixture) job(n int, age time.Duration, letGo bool) string {
	f.write(filepath.Join(f.record(n, 0), "result.json"), `{"exit_code":0}`, age)
	if letGo {
		f.write(filepath.Join(f.record(n, 0), letGoFile), "", age)
	}
	return filepath.Dir(f.write(filepath.Join(f.e.root, "worktrees", "repo", fixtureJob(n), "junk"), "x", age))
}

func (f *letGoFixture) record(n, attempt int) string {
	return filepath.Join(f.e.jobs, AttemptKey(fixtureJob(n), attempt))
}

// pass runs one where every removal frees 2 GB, and says what it removed.
func (f *letGoFixture) pass() string {
	f.t.Helper()
	list := func(st tidyStep) tidyStep {
		return tidyStep{st.name, func(ctx context.Context) []tidyItem {
			items := st.list(ctx)
			for i := range items {
				remove := items[i].remove
				items[i].remove = func(ctx context.Context) error {
					err := remove(ctx)
					if err == nil {
						f.e.cacheDisk.free += 2 * gb
					}
					return err
				}
			}
			return items
		}}
	}
	var log bytes.Buffer
	runTidy(f.t.Context(), []tidyStep{list(tidyStep{"checkouts", f.e.checkoutItems}), list(tidyStep{"mirrors", f.e.mirrorItems}), list(tidyStep{"caches", f.e.cacheItems})}, &log)
	return log.String()
}

func (f *letGoFixture) stays(what, path string) {
	f.t.Helper()
	if _, err := os.Stat(path); err != nil {
		f.t.Errorf("%s went", what)
	}
}

func (f *letGoFixture) went(what, path string) {
	f.t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		f.t.Errorf("%s stayed: %v", what, err)
	}
	if left, _ := filepath.Glob(path + ".gone*"); len(left) > 0 {
		f.t.Errorf("%s was only moved: %v", what, left)
	}
}

// A short disk is freed of what finished jobs left first, however new,
// oldest first, and only as far as needed.
func TestAShortDiskTakesFinishedJobsCheckoutsFirst(t *testing.T) {
	f := newLetGoFixture(t, 12)
	first, second, third := f.job(1, 3*time.Minute, true), f.job(2, 2*time.Minute, true), f.job(3, time.Minute, true)
	cache := filepath.Dir(f.write(filepath.Join(f.e.root, "cache", "app", "npm", "x"), "x", 5*time.Hour))
	log := f.pass() // 12 GB free to 16
	f.went("the oldest checkout", first)
	f.went("the second checkout", second)
	f.stays("the newest checkout, with room again", third)
	f.stays("a cache older than every checkout", cache)
	f.stays("a record of minutes ago", f.record(1, 0))
	if strings.Count(log, "removed the checkout") != 2 {
		t.Error(log)
	}
}

// However full the disk is, these stay.
func TestAFullDiskKeepsWhatIsStillNeeded(t *testing.T) {
	f := newLetGoFixture(t, 1)
	gone := f.job(1, time.Minute, true)
	unfetched := f.job(2, 3*time.Hour, false)
	running := f.job(3, time.Minute, true) // its first attempt ended, the second runs
	f.write(filepath.Join(f.record(3, 1), "pid"), strconv.Itoa(os.Getpid()), time.Hour)
	starting := f.job(4, time.Minute, true)
	f.write(filepath.Join(f.record(4, 1), "start"), "", time.Second)
	theirs := f.write(filepath.Join(f.e.root, "someones", "file"), "x", 100*24*time.Hour)
	loose := f.write(filepath.Join(f.e.root, "file"), "x", 100*24*time.Hour)
	young := filepath.Dir(f.write(filepath.Join(f.e.root, "cache", "app", "npm", "x"), "x", time.Minute))
	f.pass()
	f.went("the finished job's checkout", gone)
	f.stays("a result nobody fetched yet", unfetched)
	f.stays("its record", f.record(2, 0))
	f.stays("the running job's checkout", running)
	f.stays("the starting job's checkout", starting)
	f.stays("a folder that isn't Takt's", theirs)
	f.stays("a file that isn't Takt's", loose)
	f.stays("a cache of minutes ago while a job runs", young)

	// Fetched, it goes; the week of a record nobody asks for ends too.
	if err := letGo(f.record(2, 0)); err != nil {
		t.Fatal(err)
	}
	old := f.job(5, 8*24*time.Hour, false)
	f.pass()
	f.went("the checkout fetched since", unfetched)
	f.went("a checkout nobody fetched for a week", old)
}

// A cache of minutes ago goes only when no job could start otherwise and no
// other one runs.
func TestAYoungCacheGoesOnlyToLetAJobStart(t *testing.T) {
	f := newLetGoFixture(t, 12)
	cache := filepath.Dir(f.write(filepath.Join(f.e.root, "cache", "app", "npm", "x"), "x", time.Minute))
	mirror := filepath.Join(f.e.root, "mirrors", "app.git")
	f.write(filepath.Join(mirror, "HEAD"), "ref: refs/heads/main\n", time.Second)
	f.pass()
	f.stays("a young cache while jobs can start", cache)

	f.e.cacheDisk.free = 5 * gb
	mine := f.record(1, 0)
	f.write(filepath.Join(mine, "start"), "", 0)
	f.pass()
	f.stays("a young cache a starting job may use", cache)

	myAttempt = mine // that job asks
	defer func() { myAttempt = "" }()
	f.pass()
	f.went("the young cache", cache)
	f.stays("the mirror the job is about to be checked out from", mirror)
}

// A job that starts between a pass's look and its removal keeps its checkout,
// and one that starts during the removal waits for it.
func TestAStartingJobAndARemovalTakeTurns(t *testing.T) {
	f := newLetGoFixture(t, 1)
	dir := f.job(1, time.Minute, true)
	items := f.e.checkoutItems(t.Context())
	if len(items) != 1 {
		t.Fatalf("listed %v", names(items))
	}
	f.write(filepath.Join(f.record(1, 1), "start"), "", 0) // sent back to the queue, and here again
	if err := items[0].remove(t.Context()); err != errInUse {
		t.Errorf("removed: %v", err)
	}
	f.stays("the checkout", dir)

	was := cacheRoot
	cacheRoot = func() string { return f.e.root }
	defer func() { cacheRoot, myAttempt = was, "" }()
	unlock, err := filelock.Lock(jobStartLock(f.e.root))
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	go func() { passJobStart(f.record(1, 1)); close(started) }()
	select {
	case <-started:
		t.Error("it started during a removal")
	case <-time.After(200 * time.Millisecond):
	}
	unlock()
	<-started
}

// Passes at the same moment remove each thing once, and stop once there is room.
func TestPassesAtOnceFreeTheSameRoomOnce(t *testing.T) {
	f := newLetGoFixture(t, 12)
	for i := range 10 {
		f.job(i, time.Duration(20-i)*time.Second, true)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	removed := 0
	for range 8 {
		wg.Go(func() {
			unlock := lockFile(filepath.Join(f.e.root, ".evict.lock"))
			defer unlock()
			n := strings.Count(f.pass(), "removed the checkout")
			mu.Lock()
			removed += n
			mu.Unlock()
		})
	}
	wg.Wait()
	if left, _ := os.ReadDir(filepath.Join(f.e.root, "worktrees", "repo")); removed != 2 || len(left) != 8 {
		t.Errorf("removed %d, left %d", removed, len(left))
	}
}

// A worker that missed the word learns from the reaper what it may drop.
func TestTheReaperLetsGoOfWhatNobodyWaitsFor(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("LOCALAPPDATA", t.TempDir())
	n := 0
	record := func(owner string, age time.Duration) (key, dir string) {
		n++
		key = AttemptKey(fixtureJob(n), 0)
		dir = JobRuntimeDir(fixtureJob(n), 0)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(ExecRequest{Owner: owner})
		_ = os.WriteFile(filepath.Join(dir, "req.json"), raw, 0o600)
		start := filepath.Join(dir, "start")
		_ = os.WriteFile(start, nil, 0o600)
		at := time.Now().Add(-age)
		_ = os.Chtimes(start, at, at)
		return key, dir
	}
	_, over := record("us", time.Hour)
	runs, running := record("us", time.Hour)
	_, others := record("them", time.Hour)
	_, justStarted := record("us", time.Second)
	letGoAllBut([]string{runs}, 2*time.Minute, "us")
	for dir, want := range map[string]bool{over: true, running: false, others: false, justStarted: false} {
		if isLetGo(dir) != want {
			t.Errorf("%s let go: %v, want %v", filepath.Base(dir), !want, want)
		}
	}
	if err := LetGo("20261225-100000-ffffffff", 0); err != nil {
		t.Errorf("a record gone already: %v", err)
	}
}

// A probe asks for a pass whenever the disk is short, also when it was short
// a moment ago and a pass made room in between, but not over and over when
// the last pass could do nothing.
func TestAProbeAsksForAPassWhenOneCanHelp(t *testing.T) {
	defer leftNeed.Store(0)
	leftNeed.Store(0)
	for i, step := range []struct {
		free uint64 // percent
		left int32  // what a pass before it left, -1 when none ran
		want bool
	}{
		{20, -1, false},
		{14, -1, true},
		{14, 0, true}, // a pass made room, and it is gone again
		{14, 1, false},
		{9, -1, true}, // now more may go
		{9, 2, false},
		{20, -1, false},
		{14, -1, true},
	} {
		if step.left >= 0 {
			leftNeed.Store(step.left)
		}
		noteWorkDisk(&model.VMDisk{FreeBytes: step.free, SizeBytes: 100})
		asked := false
		select {
		case <-tidyAsked:
			asked = true
		default:
		}
		if asked != step.want {
			t.Errorf("step %d: asked %v, want %v", i, asked, step.want)
		}
	}
}
