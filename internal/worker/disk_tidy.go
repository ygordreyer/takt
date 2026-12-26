package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"takt.now/takt/internal/filelock"
	"takt.now/takt/internal/gitship"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/paths"
)

// The disk policy's passes and the steps every OS shares: job checkouts and
// project caches. Docker and VM images are the OS's own (disk_unix.go);
// native Windows has neither (disk_windows.go).

// diskSet gives one tidyDisk per disk, so a cache dir and Docker on the
// same disk share their budget.
type diskSet map[string]*tidyDisk

func (s diskSet) at(name, path string) *tidyDisk {
	free, size, dev, ok := statDisk(path)
	if !ok {
		return nil
	}
	if d, have := s[dev]; have {
		return d
	}
	d := &tidyDisk{name: name, free: free, size: size, stat: func() (uint64, uint64, bool) {
		f, sz, _, ok := statDisk(path)
		return f, sz, ok
	}}
	s[dev] = d
	return d
}

func lockFile(path string) func() {
	unlock, _ := filelock.Lock(path)
	return unlock
}

// jobRecord is what the runtime directories of a job's attempts say.
type jobRecord struct {
	ended     time.Time // when its last attempt wrote its result
	running   bool
	unfetched bool     // the coordinator hasn't let go of an attempt with a result
	letGo     bool     // the coordinator let go of all of them
	dirs      []string // its attempts' runtime directories
	live      []string // those of attempts that run, or may
}

// jobRecords reads the runtime directories of the attempts of job only, or of all.
func (e *tidyEnv) jobRecords(only string) (map[string]*jobRecord, error) {
	jobs := map[string]*jobRecord{}
	attempts, err := os.ReadDir(e.jobs)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	for _, a := range attempts {
		id, attempt, ok := splitAttemptKey(a.Name())
		if only != "" && id != only {
			continue
		}
		info, err := a.Info()
		if !ok || err != nil || !a.IsDir() {
			continue
		}
		j := jobs[id]
		if j == nil {
			j = &jobRecord{letGo: true}
			jobs[id] = j
		}
		dir := filepath.Join(e.jobs, a.Name())
		j.dirs = append(j.dirs, dir)
		letGo, running := isLetGo(dir), false
		j.letGo = j.letGo && letGo
		if res, err := os.Stat(filepath.Join(dir, "result.json")); err == nil {
			j.ended = latest(j.ended, res.ModTime())
			j.unfetched = j.unfetched || !letGo
		} else if !os.IsNotExist(err) {
			running = true
		} else {
			// Cancellation can stop the runner before it writes a result.
			// A missing pid is ambiguous during startup. Keep that case for
			// the full record lifetime, and check live runners even then.
			used := info.ModTime()
			if log, err := os.Stat(filepath.Join(dir, "output.log")); err == nil {
				used = latest(used, log.ModTime())
			} else if !os.IsNotExist(err) {
				running = true
			}
			pid := readPIDFile(dir)
			if (e.now.Sub(used) < recentlyUsed && !(letGo && pid > 0)) || (pid <= 0 && e.now.Sub(used) < jobRecordMaxAge) ||
				checkoutRunnerAlive(dir, id, attempt) {
				running = true
			}
			j.ended = latest(j.ended, used)
		}
		if running {
			j.running = true
			j.live = append(j.live, dir)
		}
	}
	return jobs, nil
}

// checkoutItems: each job's checkout of its snapshot (worktrees/<repo>/<job>)
// and its attempts' runtime directories (their log and result). Nothing
// reads them once the coordinator let go of the job, so a checkout goes
// checkoutMaxAge after the job ended and a runtime directory jobRecordMaxAge
// after. Under pressure they go sooner: the checkouts before anything else
// and however new, oldest first. Until the coordinator let go both stay for
// jobRecordMaxAge, and while an attempt of the job runs they always do.
func (e *tidyEnv) checkoutItems(ctx context.Context) []tidyItem {
	jobs, err := e.jobRecords("")
	if err != nil {
		return nil // Never mistake unreadable records for orphaned checkouts.
	}

	var out []tidyItem
	add := func(path, what string, used time.Time, maxAge time.Duration, j *jobRecord) {
		if e.now.Sub(used) < recentlyUsed {
			return
		}
		if j != nil && j.unfetched && e.now.Sub(used) <= jobRecordMaxAge {
			return
		}
		out = append(out, tidyItem{path: path, what: what, kind: tidyCheckouts, disk: e.cacheDisk, used: used,
			expired: e.now.Sub(used) > maxAge,
			remove:  func(ctx context.Context) error { return removeCache(ctx, path) }})
	}
	// A container can outlive a terminated runner. Protect the record
	// too, so the next pass still knows about the attempt.
	_, mounted, err := e.liveMounts(ctx)
	if err != nil {
		return nil
	}
	repos, _ := os.ReadDir(filepath.Join(e.root, "worktrees"))
	for _, r := range repos {
		if !r.IsDir() {
			continue
		}
		repo := filepath.Join(e.root, "worktrees", r.Name())
		checkouts, _ := os.ReadDir(repo)
		if len(checkouts) == 0 && !e.preview {
			_ = os.Remove(repo)
			continue
		}
		for _, c := range checkouts {
			info, err := c.Info()
			if err != nil || !c.IsDir() {
				continue
			}
			used := info.ModTime()
			j := jobs[sanitizeUnit(c.Name())]
			if inUse(filepath.Join(repo, c.Name()), mounted) {
				if j != nil {
					j.running = true
				}
				continue
			}
			if j != nil {
				if j.running {
					continue
				}
				used = latest(used, j.ended)
			}
			path, what := filepath.Join(repo, c.Name()), "the checkout of job "+c.Name()
			if j != nil && j.letGo {
				id := sanitizeUnit(c.Name())
				out = append(out, tidyItem{path: path, what: what, kind: tidyCheckouts, disk: e.cacheDisk, used: used, spent: true,
					expired: e.now.Sub(used) > checkoutMaxAge,
					remove: func(ctx context.Context) error {
						return e.takeAway(ctx, path, func() bool { return e.letGoOf(id) })
					}})
				continue
			}
			add(path, what, used, checkoutMaxAge, j)
		}
	}
	for id, j := range jobs {
		if j.running {
			continue
		}
		for _, dir := range j.dirs {
			add(dir, "the record of job "+id+" ("+filepath.Base(dir)+")", j.ended, jobRecordMaxAge, j)
		}
	}
	return out
}

// mirrorItems: each repository's mirror (mirrors/<repo>.git), the snapshots
// the coordinator sent, which job checkouts are made from. One that took no
// snapshot and no checkout for mirrorMaxAge goes, with its folder of
// checkouts: a repository no longer worked on, or a store of its own that
// a worktree had before worktrees shared their repository's. Under
// pressure one goes sooner, least recently used first like everything
// else. Never while a checkout of it is left. A bundle left half received
// by a worker that stopped goes after a day.
func (e *tidyEnv) mirrorItems(context.Context) []tidyItem {
	dir := filepath.Join(e.root, "mirrors")
	entries, _ := os.ReadDir(dir)
	var out []tidyItem
	for _, m := range entries {
		path := filepath.Join(dir, m.Name())
		if !m.IsDir() {
			info, err := m.Info()
			if err == nil && strings.HasPrefix(m.Name(), "receive-") && strings.HasSuffix(m.Name(), ".bundle") && e.now.Sub(info.ModTime()) > 24*time.Hour {
				out = append(out, tidyItem{what: "a partly received bundle " + m.Name(), kind: tidyMirrors, disk: e.cacheDisk, used: info.ModTime(), expired: true,
					remove: func(context.Context) error { return os.Remove(path) }})
			}
			continue
		}
		id, ok := strings.CutSuffix(m.Name(), ".git")
		if !ok {
			continue
		}
		checkouts := filepath.Join(e.root, "worktrees", id)
		if left, _ := os.ReadDir(checkouts); len(left) > 0 {
			continue
		}
		used := gitship.LastUsed(path)
		if e.now.Sub(used) < recentlyUsed {
			continue
		}
		out = append(out, tidyItem{what: "the mirror of " + id, kind: tidyMirrors, disk: e.cacheDisk, used: used, expired: e.now.Sub(used) > mirrorMaxAge,
			remove: func(ctx context.Context) error {
				unlock := lockFile(path + ".lock")
				defer unlock()
				_ = os.Remove(checkouts)
				return removeCache(ctx, path)
			}})
	}
	return out
}

// taktDirs are the directories Takt keeps in its cache dir. Anything else
// there isn't Takt's: a pass leaves it alone and names it.
var taktDirs = map[string]bool{"cache": true, "worktrees": true, "mirrors": true, "jobs": true, "canary": true,
	"images": true, "locks": true, "used": true, "registry": true, "pushes": true, "linux-vm": true, "keep-awake": true, "shims": true}

// leftoverItems: canary builds canaryMaxAge after they were fetched (under
// pressure sooner).
func (e *tidyEnv) leftoverItems(context.Context) []tidyItem {
	var out []tidyItem
	dir := filepath.Join(e.root, "canary")
	builds, _ := os.ReadDir(dir)
	for _, b := range builds {
		info, err := b.Info()
		if err != nil || b.IsDir() || e.now.Sub(info.ModTime()) < recentlyUsed {
			continue
		}
		path := filepath.Join(dir, b.Name())
		out = append(out, tidyItem{what: "canary build " + b.Name(), kind: tidyCanaries, disk: e.cacheDisk, used: info.ModTime(),
			expired: e.now.Sub(info.ModTime()) > canaryMaxAge, bytes: uint64(info.Size()),
			remove: func(context.Context) error { return os.Remove(path) }})
	}
	return out
}

// unknownDirs names the directories in the cache dir that aren't Takt's
// (a project's script may write there), at most a few.
func unknownDirs(root string) []string {
	entries, _ := os.ReadDir(root)
	var out []string
	n := 0
	for _, en := range entries {
		if !en.IsDir() || taktDirs[en.Name()] {
			continue
		}
		if n++; n <= 5 {
			out = append(out, en.Name())
		}
	}
	if n > 5 {
		out = append(out, fmt.Sprintf("%d more", n-5))
	}
	return out
}

type dImage struct {
	ID      string
	Tags    []string
	Labels  map[string]string
	Created time.Time
	LastTag time.Time
}

type dContainer struct {
	ID       string
	State    string // running, exited, created, ...
	Labels   map[string]string
	ImageID  string
	Created  time.Time
	Finished time.Time
	Volumes  []string // named volumes it mounts
	Binds    []string // host paths it mounts
}

func (c dContainer) running() bool {
	return c.State == "running" || c.State == "paused" || c.State == "restarting" || c.State == "removing"
}

type dVolume struct {
	Name    string
	Labels  map[string]string
	Created time.Time
}

type dNetwork struct {
	ID      string
	Name    string
	Labels  map[string]string
	Created time.Time
	Used    bool // a running container is on it
}

// dockerOps is what tidying needs from Docker; tests fake it.
type dockerOps interface {
	Images(ctx context.Context) ([]dImage, error)
	Containers(ctx context.Context) ([]dContainer, error)
	Volumes(ctx context.Context) ([]dVolume, error)
	Networks(ctx context.Context) ([]dNetwork, error)
	// PruneBuildCache removes build cache unused for olderThan.
	PruneBuildCache(ctx context.Context, olderThan time.Duration) error
	RemoveImage(ctx context.Context, ref string) error
	RemoveContainer(ctx context.Context, id string) error
	RemoveVolume(ctx context.Context, name string) error
	RemoveNetwork(ctx context.Context, id string) error // refuses one in use
	// TaktBytes is how much of Docker's disk the policy could free (Takt's
	// images other than each project's newest, its volumes), 0 when unknown.
	TaktBytes(ctx context.Context) uint64
}

// loggedDocker says, once a pass, what Docker couldn't list: the pass then
// leaves everything it would have to know that for, and would otherwise
// look as if it had nothing to remove.
type loggedDocker struct {
	dockerOps
	log  io.Writer
	said map[string]bool
}

func (d *loggedDocker) note(what string, err error) {
	if err != nil && !d.said[what] {
		d.said[what] = true
		fmt.Fprintf(d.log, "takt: couldn't list Docker's %s, so what depends on them stays: %s\n", what, lastLines(err.Error(), 1))
	}
}

func (d *loggedDocker) Images(ctx context.Context) ([]dImage, error) {
	out, err := d.dockerOps.Images(ctx)
	d.note("images", err)
	return out, err
}

func (d *loggedDocker) Containers(ctx context.Context) ([]dContainer, error) {
	out, err := d.dockerOps.Containers(ctx)
	d.note("containers", err)
	return out, err
}

func (d *loggedDocker) Volumes(ctx context.Context) ([]dVolume, error) {
	out, err := d.dockerOps.Volumes(ctx)
	d.note("volumes", err)
	return out, err
}

func (d *loggedDocker) Networks(ctx context.Context) ([]dNetwork, error) {
	out, err := d.dockerOps.Networks(ctx)
	d.note("networks", err)
	return out, err
}

var imageVolumeRe = regexp.MustCompile(`^takt-(.+)-vol-.+$`)

// isImageVolumeCache says whether v keeps a VOLUME a project's image
// declares (imageVolumeMounts), and names the project.
func isImageVolumeCache(v dVolume) (string, bool) {
	if p := v.Labels["takt.project"]; p != "" && v.Labels["takt.cache"] != "" {
		return p, true
	}
	if m := imageVolumeRe.FindStringSubmatch(v.Name); m != nil {
		return m[1], true
	}
	return "", false
}

var cacheRoot = paths.CacheDir

type tidyEnv struct {
	sizes      map[string]uint64 // hourly worker storage measurement
	now        time.Time
	root       string    // Takt's cache directory
	jobs       string    // the attempts' runtime directories (JobRuntimeDir)
	docker     dockerOps // nil: no Docker on this machine
	cacheDisk  *tidyDisk
	dockerDisk *tidyDisk
	vmDisk     *tidyDisk // where VM images live
	// ownedVM: this is a VM Takt owns, whose Docker is all Takt's.
	ownedVM bool
	preview bool // a dry run must not even remove empty project directories
	// vmImages lists the VM image items of this OS (Windows on Linux, Tart on a Mac).
	vmImages func(e *tidyEnv, ctx context.Context) []tidyItem
}

func mountedVolumes(ctrs []dContainer) map[string]bool {
	m := map[string]bool{}
	for _, c := range ctrs {
		for _, v := range c.Volumes {
			m[v] = true
		}
	}
	return m
}

// inUse says whether path, or anything under it, is mounted by a job.
func inUse(path string, mounted map[string]bool) bool {
	for m := range mounted {
		if m == path || strings.HasPrefix(m, path+"/") {
			return true
		}
	}
	return false
}

func (e *tidyEnv) liveMounts(ctx context.Context) ([]dContainer, map[string]bool, error) {
	mounted := map[string]bool{}
	var ctrs []dContainer
	if e.docker != nil {
		var err error
		if ctrs, err = e.docker.Containers(ctx); err != nil {
			return nil, nil, err // can't tell what running jobs mount
		}
		for _, c := range ctrs {
			if c.running() || c.State == "created" { // created: about to run
				for _, b := range c.Binds {
					mounted[b] = true
				}
			}
		}
	}
	return ctrs, mounted, nil
}

// cacheItems: each project's caches in the cache dir, and the volumes its
// image declares. Unused for projectCacheMaxAge they go; under pressure
// the least recently used go first. One used within recentlyUsed goes only
// when no job could start otherwise and no other job runs or starts. A cargo
// target dir over its cap (cargoTargetCap) goes whole once no job holds it.
func (e *tidyEnv) cacheItems(ctx context.Context) []tidyItem {
	ctrs, mounted, err := e.liveMounts(ctx)
	if err != nil {
		return nil
	}
	var out []tidyItem
	takeYoung := e.cacheDisk.below(leastFreePercent()) && e.noOtherJob()
	projectUse := map[string]time.Time{}
	projects, _ := os.ReadDir(filepath.Join(e.root, "cache"))
	for _, p := range projects {
		if !p.IsDir() {
			continue
		}
		dir := filepath.Join(e.root, "cache", p.Name())
		entries, _ := os.ReadDir(dir)
		if len(entries) == 0 {
			if !e.preview {
				_ = os.Remove(dir)
			}
			continue
		}
		if len(entries) == 1 && entries[0].Name() == cargoTargetLockName {
			// All its caches went: the lock of its cargo target dir is left.
			if !e.preview {
				if unlock, ok := filelock.TryLock(filepath.Join(dir, cargoTargetLockName)); ok {
					_ = os.RemoveAll(dir)
					unlock()
				}
			}
			continue
		}
		for _, en := range entries {
			info, err := en.Info()
			if err != nil || !en.IsDir() {
				continue
			}
			path := filepath.Join(dir, en.Name())
			used := info.ModTime()
			projectUse[p.Name()] = latest(projectUse[p.Name()], used)
			young := e.now.Sub(used) < recentlyUsed
			if inUse(path, mounted) || young && !takeYoung {
				continue
			}
			remove := func(ctx context.Context) error { return removeCache(ctx, path) }
			if young {
				remove = func(ctx context.Context) error { return e.takeAway(ctx, path, e.noOtherJob) }
			}
			what, overCap := path, false
			isTarget, spare := isCargoTarget(en.Name())
			if isTarget {
				// Past its cap a target goes whole, as a cache past its age.
				size, measured := e.sizes[path]
				if !measured {
					size = dirBytes(path)
				}
				if limit := cargoTargetCap(diskSize(e.cacheDisk)); size > limit {
					overCap = true
					what = fmt.Sprintf("%s (over its cap of %d GB)", path, limit>>30)
				}
				lock := cargoTargetLock(dir)
				remove = func(ctx context.Context) error {
					unlock, ok := filelock.TryLock(lock)
					if !ok {
						return errInUse // a job holds it
					}
					defer unlock()
					if young {
						return e.takeAway(ctx, path, e.noOtherJob)
					}
					return removeCache(ctx, path)
				}
			}
			out = append(out, tidyItem{path: path, what: what, kind: tidyCaches, disk: e.cacheDisk, used: used, young: young,
				expired: !young && overCap || e.now.Sub(used) > projectCacheMaxAge || (spare && e.now.Sub(used) > cargoSpareMaxAge), remove: remove})
		}
	}
	if e.docker == nil {
		return out
	}
	vols, err := e.docker.Volumes(ctx)
	if err != nil {
		return out
	}
	mountedVols := mountedVolumes(ctrs)
	for _, v := range vols {
		project, ok := isImageVolumeCache(v)
		if !ok || mountedVols[v.Name] {
			continue
		}
		used := projectUse[project]
		if used.IsZero() {
			used = v.Created
		}
		if e.now.Sub(used) < recentlyUsed {
			continue
		}
		name := v.Name
		out = append(out, tidyItem{what: "volume " + name, kind: tidyCaches, disk: e.dockerDisk, used: used,
			expired: e.now.Sub(used) > projectCacheMaxAge,
			remove:  func(ctx context.Context) error { return e.docker.RemoveVolume(ctx, name) }})
	}
	return out
}

// diskSize is d's size, 0 when unknown.
func diskSize(d *tidyDisk) uint64 {
	if d == nil {
		return 0
	}
	return d.size
}

// CacheSweep reports a manual pass over this worker's project caches.
type CacheSweep struct {
	Candidates []string `json:"candidates,omitempty"`
	FreedBytes uint64   `json:"freed_bytes"`
}

func SweepProjectCaches(ctx context.Context, log io.Writer, dry bool) (CacheSweep, error) {
	root := cacheRoot()
	if _, err := os.Stat(root); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return CacheSweep{}, nil
		}
		return CacheSweep{}, err
	}
	if !dry {
		unlock, err := filelock.Lock(filepath.Join(root, ".evict.lock"))
		if err != nil {
			return CacheSweep{}, err
		}
		defer unlock()
	}
	e := newTidyEnv(ctx, root, true)
	e.preview = dry
	if dry {
		var plan CacheSweep
		for _, item := range e.cacheItems(ctx) {
			if item.disk.refresh(); item.due() {
				plan.Candidates = append(plan.Candidates, item.what)
			}
		}
		slices.Sort(plan.Candidates)
		return plan, ctx.Err()
	}
	report := runTidy(ctx, []tidyStep{{tidyCaches, e.cacheItems}}, log)
	return CacheSweep{FreedBytes: report.total()}, ctx.Err()
}

// measure adds up, per disk, what the policy could remove: job checkouts,
// mirrors, project caches and canary builds, Takt's images and volumes, and VM images no longer needed.
// The registry and a needed VM image stay whatever the policy does, and
// what isn't Takt's isn't its to remove, so neither counts against
// maxTaktPercent.
func (e *tidyEnv) measure(ctx context.Context) {
	if e.cacheDisk != nil {
		e.measureProjects()
		for _, dir := range []string{"mirrors", "canary"} {
			e.cacheDisk.takt += dirBytes(filepath.Join(e.root, dir))
		}
	}
	if e.docker != nil && e.dockerDisk != nil {
		e.dockerDisk.takt += e.docker.TaktBytes(ctx)
	}
	if e.vmImages != nil {
		for _, it := range e.vmImages(e, ctx) {
			if it.disk != nil {
				it.disk.takt += it.bytes
			}
		}
	}
}

// tidyDisks runs one pass over this machine (and whatever tidyElsewhere
// covers, a Mac's Linux VM), one at a time across processes.
func tidyDisks(ctx context.Context, log io.Writer, measure bool) tidyReport {
	root := cacheRoot()
	if err := os.MkdirAll(root, 0o755); err != nil {
		return tidyReport{}
	}
	unlock := lockFile(filepath.Join(root, ".evict.lock"))
	defer unlock()
	return tidyDisksLocked(ctx, root, log, measure)
}

// tidyDisksLocked is tidyDisks for one that holds the lock.
func tidyDisksLocked(ctx context.Context, root string, log io.Writer, measure bool) tidyReport {
	e := newTidyEnv(ctx, root, measure)
	if e.docker != nil {
		e.docker = &loggedDocker{dockerOps: e.docker, log: log, said: map[string]bool{}}
	}
	rep := runTidy(ctx, e.steps(), log)
	if measure {
		if snapshot := e.storage(ctx); snapshot != nil {
			measuredStorage.Store(snapshot)
		}
	}
	for _, d := range e.disks() {
		if note := shortNote(d); note != "" {
			rep.Short = append(rep.Short, note)
		}
	}
	rep.Unknown = unknownDirs(root)
	rep.merge(tidyElsewhere(ctx, log))
	return rep
}

// disks are the disks the pass looked at, each once.
func (e *tidyEnv) disks() []*tidyDisk {
	var out []*tidyDisk
	for _, d := range []*tidyDisk{e.cacheDisk, e.dockerDisk, e.vmDisk} {
		if d != nil && !slices.Contains(out, d) {
			out = append(out, d)
		}
	}
	return out
}

// keepDisksTidy runs a pass every DiskTidyEvery, the first a few minutes
// after the worker starts, and one at once whenever a look every
// diskCheckEvery, or one asked for (askTidy), finds a disk short of free space. Only the hourly pass
// measures Takt's share (a walk of the whole cache dir): a short disk is
// under pressure whatever the share.
func keepDisksTidy(ctx context.Context) {
	last := time.Now().Add(diskCheckEvery - DiskTidyEvery) // the first pass a few minutes in
	var asked time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(diskCheckEvery):
		case <-tidyAsked:
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Until(asked.Add(tidyAskedEvery))):
			}
		}
		hourly := time.Since(last) >= DiskTidyEvery
		if !hourly && !disksShort(ctx, keepFreePercent) {
			continue
		}
		if hourly {
			last = time.Now()
		}
		pctx, cancel := context.WithTimeout(ctx, 50*time.Minute)
		tidyAsWorker(pctx, os.Stderr, hourly)
		cancel()
		leftNeed.Store(need(workDisk(ctx)))
		asked = time.Now()
	}
}

// tidyAsWorker is the worker's own pass, not a job's. A VM's takt tidies the
// VM, and only a job's start brought it to this build: until one came, the
// VM kept the old build's rules and bugs. So the worker updates it first. A
// job's pass doesn't: a canary's would put its build over the live one.
func tidyAsWorker(ctx context.Context, log io.Writer, measure bool) {
	if err := updateVMTakt(ctx, log); err != nil {
		fmt.Fprintf(log, "takt: couldn't update takt in the Linux VM before tidying it: %s\n", lastLines(err.Error(), 1))
	}
	reportTidy(ctx, tidyMachineName(), tidyDisks(ctx, log, measure))
}

// disksShort says whether a disk jobs write to (the cache dir's, Docker's)
// has less than pct percent free.
func disksShort(ctx context.Context, pct uint64) bool {
	if free, size, _, ok := statDisk(cacheRoot()); ok && free*100 < size*pct {
		return true
	}
	free, size, ok := dockerDiskSpace(ctx)
	return ok && free*100 < size*pct
}

// workDisk is the disk jobs write to here that has the least free share
// (the cache dir's, Docker's), for the scheduler; nil when unknown.
func workDisk(ctx context.Context) *model.VMDisk {
	free, size, _, ok := statDisk(cacheRoot())
	if dfree, dsize, dok := dockerDiskSpace(ctx); dok && dsize > 0 && (!ok || size == 0 || float64(dfree)/float64(dsize) < float64(free)/float64(size)) {
		free, size, ok = dfree, dsize, true
	}
	if !ok || size == 0 {
		return nil
	}
	return &model.VMDisk{Name: "disk", FreeBytes: free, SizeBytes: size, At: time.Now()}
}

// leastFreePercent is how much of this machine's, or VM's, disk must be
// free for a job to start.
func leastFreePercent() uint64 {
	if ownedVM {
		return vmMinFreePercent
	}
	return minFreePercent
}

// tidyBeforeJob runs a pass before a job builds or starts when a disk it
// writes to has less than keepFreePercent free. With less than
// leastFreePercent free after it, it says why the job can't start here, so
// the job goes back to the queue rather than filling the disk.
func tidyBeforeJob(out io.Writer) string {
	root := cacheRoot()
	_ = os.MkdirAll(root, 0o755)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if !disksShort(ctx, keepFreePercent) {
		return ""
	}
	log := out
	if !ownedVM {
		log = os.Stderr // the worker's log: what it removes was no part of this job
	}
	rep := tidyIfShort(ctx, log)
	reportTidy(ctx, tidyMachineName(), rep)
	least := leastFreePercent()
	if !disksShort(ctx, least) {
		return ""
	}
	return fmt.Sprintf("this machine's disk has less than %d%% free after Takt removed what it could (%s)", least, strings.Join(rep.Short, ", "))
}

// withoutRoom ends an attempt that found the disk too full. It uses up the
// attempt first, so nothing of it can start any more. In a VM only its host
// could do that, and the job had its start when the VM took it.
func (req *ExecRequest) withoutRoom(why string) ExecResult {
	res := ExecResult{ExitCode: 1, InfraError: why, NoRoom: workDisk(context.Background())}
	if res.NoRoom == nil {
		res.NoRoom = &model.VMDisk{Name: "disk", At: time.Now()}
	}
	if req.gate == nil || req.gate.used {
		return res
	}
	if err := createOnce(req.gate.dir, launchFile, launchVoided); err == nil {
		res.InfraError = LaunchVoid + ": " + why
	} else if _, voided := launchState(req.gate.dir); voided {
		res.InfraError = LaunchVoid
	}
	return res
}

// runTidyDiskCLI is `takt worker tidy-disk [--vm]`: one pass, then what it
// freed and Docker's disk as JSON on stdout. A Mac runs it in its Linux VM
// and a Windows machine in its WSL distro, with --vm: everything in that
// VM's Docker is Takt's.
func runTidyDiskCLI(args []string) int {
	for _, a := range args {
		if a == "--vm" {
			ownedVM = true
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Minute)
	defer cancel()
	rep := tidyDisks(ctx, os.Stderr, true)
	rep.DiskFree, rep.DiskSize, _ = dockerDiskSpace(ctx)
	if rep.total() > 0 && runtime.GOOS == "linux" {
		// Hand freed blocks back to the disk image (the Mac's, in its VM).
		_ = exec.CommandContext(ctx, "sudo", "-n", "fstrim", "-a").Run()
	}
	b, _ := json.Marshal(rep)
	fmt.Println(string(b))
	return 0
}
