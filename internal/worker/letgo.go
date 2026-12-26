package worker

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"time"

	"takt.now/takt/internal/filelock"
	"takt.now/takt/internal/model"
)

// What a finished job left goes as soon as its disk is short, once the
// coordinator has let go of it: it has the job's result and files, or wants
// neither. Until it says so they stay, however short the disk is.

// letGoFile in an attempt's runtime directory says the coordinator let go
// of the attempt.
const letGoFile = "let-go"

func isLetGo(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, letGoFile))
	return err == nil
}

// LetGo records that the coordinator is done with a job's attempt, and has
// the disk tidied when it is short.
func LetGo(job string, attempt int) error {
	if err := letGo(JobRuntimeDir(job, attempt)); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if disksShort(ctx, keepFreePercent) {
		askTidy()
	}
	return nil
}

func letGo(dir string) error {
	f, err := os.OpenFile(filepath.Join(dir, letGoFile), os.O_CREATE|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrNotExist) {
		return nil // its record is gone already
	}
	if err != nil {
		return err
	}
	return f.Close()
}

// letGoAllBut lets go of the attempts owner started more than grace ago and
// doesn't run any more: LetGo may not have reached this worker. running are
// the keys of those it does run.
func letGoAllBut(running []string, grace time.Duration, owner string) {
	runs := map[string]bool{}
	for _, k := range running {
		runs[k] = true
	}
	jobs := filepath.Dir(JobRuntimeDir("job", 0))
	entries, _ := os.ReadDir(jobs)
	some := false
	for _, en := range entries {
		dir := filepath.Join(jobs, en.Name())
		job, attempt, ok := splitAttemptKey(en.Name())
		if !ok || runs[AttemptKey(job, attempt)] || !coordinatorJobID.MatchString(job) || isLetGo(dir) {
			continue
		}
		info, err := os.Stat(filepath.Join(dir, "start"))
		if err != nil || time.Since(info.ModTime()) < grace || !OwnsJob(job, owner) {
			continue
		}
		some = letGo(dir) == nil || some
	}
	if some && disksShort(context.Background(), keepFreePercent) {
		askTidy()
	}
}

// tidyAsked has the worker's loop (keepDisksTidy) look at its disks now.
var tidyAsked = make(chan struct{}, 1)

// tidyAskedEvery is the least time between two passes that were asked for.
const tidyAskedEvery = 3 * time.Second

func askTidy() {
	select {
	case tidyAsked <- struct{}{}:
	default:
	}
}

// need is how much d needs a pass: not (0), it is short (1), or so short that
// no job can start (2), when more may go.
func need(d *model.VMDisk) int32 {
	switch {
	case d == nil || d.SizeBytes == 0 || d.FreeBytes*100 >= d.SizeBytes*keepFreePercent:
		return 0
	case d.FreeBytes*100 >= d.SizeBytes*leastFreePercent():
		return 1
	}
	return 2
}

// leftNeed is the need the worker's last pass couldn't end.
var leftNeed atomic.Int32

// noteWorkDisk has a disk tidied as soon as a probe finds it short, unless a
// pass just did what it could about that.
func noteWorkDisk(d *model.VMDisk) {
	n := need(d)
	if n == 0 {
		leftNeed.Store(0)
	}
	if n > leftNeed.Load() {
		askTidy()
	}
}

// jobStartLock is held while something a starting job may be about to use is
// checked once more and moved out of the way.
func jobStartLock(root string) string { return filepath.Join(root, "locks", "job-start.lock") }

// myAttempt is the runtime directory of the attempt this process runs.
var myAttempt string

// passJobStart comes after an attempt's runtime directory was made and before
// anything of the job is used: a pass that didn't see the directory yet has
// moved away what it removes when this returns, and a later one sees it.
func passJobStart(dir string) {
	myAttempt = dir
	if unlock, err := filelock.LockShared(jobStartLock(cacheRoot())); err == nil {
		unlock()
	}
}

// takeAway removes path if unused still says so while no job can start.
func (e *tidyEnv) takeAway(ctx context.Context, path string, unused func() bool) error {
	unlock, err := filelock.Lock(jobStartLock(e.root))
	if err != nil {
		return err
	}
	if !unused() {
		unlock()
		return errInUse
	}
	// Removing it can take a while, which no job should wait for.
	aside := path + ".gone-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	if os.Rename(path, aside) != nil {
		defer unlock()
		return removeCache(ctx, path)
	}
	unlock()
	return removeCache(ctx, aside)
}

// letGoOf says whether the coordinator let go of every attempt of job here,
// and none runs.
func (e *tidyEnv) letGoOf(job string) bool {
	records, err := e.jobRecords(job)
	j := records[job]
	return err == nil && j != nil && j.letGo && !j.running
}

// noOtherJob says whether no attempt but this process's own runs or starts.
func (e *tidyEnv) noOtherJob() bool {
	records, err := e.jobRecords("")
	if err != nil || e.ownedVM { // a VM has no records of its jobs
		return false
	}
	for _, j := range records {
		for _, dir := range j.live {
			if dir != myAttempt {
				return false
			}
		}
	}
	return true
}

// tidyIfShort is tidyDisks for a job that found a disk short. Another job's
// pass may have made room while this one waited for its turn.
func tidyIfShort(ctx context.Context, log io.Writer) tidyReport {
	root := cacheRoot()
	unlock := lockFile(filepath.Join(root, ".evict.lock"))
	defer unlock()
	if !disksShort(ctx, keepFreePercent) {
		return tidyReport{}
	}
	return tidyDisksLocked(ctx, root, log, false)
}
