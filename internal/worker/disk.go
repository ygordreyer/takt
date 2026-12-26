package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"takt.now/takt/internal/paths"
)

// Takt's disk policy. Everything Takt keeps on a worker (job checkouts,
// repository mirrors, project images, containers and volumes, per-project
// caches, VM images) can be rebuilt, and nothing else would ever remove it,
// so the worker tidies it itself: every hour, every few minutes while a disk
// is short of space, and before a job when it is.
//
// One rule: anything past its age rule, and anything orphaned, goes on
// every pass whatever the free space. When a disk is under pressure (less
// than keepFreePercent of it free, or Takt's own files over maxTaktPercent
// of it), everything else of Takt's goes too: first the checkouts of finished
// jobs the coordinator let go of (letgo.go), however new, then the rest,
// least recently used first whatever its kind, until the disk is back within
// budget. Nothing a running job uses is ever touched, nor the result of a job
// the coordinator hasn't fetched yet. Something used in the last recentlyUsed
// stays too, except a project's cache when no job could start otherwise and
// none runs. Nothing goes that isn't Takt's, with one
// exception: Docker's build cache, which Takt's builds share with
// everyone else's on the machine, goes by the same order when the disk is
// short of free space (not merely over Takt's share, which it isn't part
// of), and the event says so. Directories in the cache dir that aren't
// Takt's stay, and the event names them.

// The rules, in one place.
const (
	// maxTaktPercent: what the policy may remove (project caches, checkouts,
	// mirrors, Takt's images and volumes, VM images no longer needed) may
	// take at most this much of a disk before the least recently used go.
	// What it can't remove (the registry, a needed VM image) doesn't count.
	maxTaktPercent = 25
	// minFreePercent: with less than this free after a pass, the worker
	// takes no new job until it has more (the scheduler places none here
	// either), since a job filling the disk would take the machine down.
	minFreePercent = paths.MinFreePercent
	// DiskTidyEvery is how often the worker tidies on its own (and the
	// coordinator collects its registry's garbage).
	DiskTidyEvery = time.Hour
	// diskCheckEvery: between passes, the worker looks this often whether a
	// disk is short of space, and tidies at once when one is.
	diskCheckEvery = 5 * time.Minute
	// buildCacheMaxAge: in a VM Takt owns, build cache unused this long goes.
	buildCacheMaxAge = 7 * 24 * time.Hour
	// imageMaxAge: a Takt image unused this long goes, except each
	// project's newest, which stays until a newer one replaces it or the
	// disk is under pressure.
	imageMaxAge = 7 * 24 * time.Hour
	// projectCacheMaxAge: a project's build and package caches (directories
	// in the cache dir, and the volumes its image declares) unused this long go.
	projectCacheMaxAge = 14 * 24 * time.Hour
	// cargoTargetMax: a project's cargo target dir may take this much, or
	// cargoTargetMaxPercent of its disk when that is less. Cargo never
	// removes what it built, so one built every day grows by tens of GB a
	// week; past its cap the whole dir goes on the next pass that finds no
	// job holding it, like a cache past its age.
	cargoTargetMax        = 30 << 30
	cargoTargetMaxPercent = 10
	// cargoTargetLockName is the lock file beside a project's cargo target
	// dir: jobs hold it shared, a removal exclusively.
	cargoTargetLockName = ".cargo-target.lock"
	// cargoTarget is a project's first cargo target dir, in its cache dir.
	// It was one per image, and every Dockerfile change left another of
	// tens of GB behind; cargo itself rebuilds what a new toolchain changes.
	// Jobs that run at once each get one of their own (cargoTargetName):
	// in a shared one, cargo's lock makes them build one after another, and
	// jobs on different commits overwrite each other's crates.
	cargoTarget = "cargo-target"
	// cargoTargetsMax is how many cargo target dirs a project may have:
	// jobs beyond it share the first, as all did before.
	cargoTargetsMax = 12
	// cargoTargetUse is the lock file in a cargo target dir that the one
	// job building into it holds.
	cargoTargetUse = ".takt-use"
	// cargoSpareMaxAge: a cargo target dir beyond the first that no job
	// has used this long goes whole. Each is tens of GB, and a project
	// needs as many only while that many of its jobs run at once.
	cargoSpareMaxAge = 24 * time.Hour
	// vmImageMaxAge: a VM image this machine's settings no longer need
	// (an old Tart image, the Windows image once Windows VMs are off) goes
	// after this long unused. Images the settings need always stay.
	vmImageMaxAge = 30 * 24 * time.Hour
	// checkoutMaxAge: a job's checkout goes this long after the job ended,
	// once the coordinator let go of it.
	checkoutMaxAge = 24 * time.Hour
	// mirrorMaxAge: a repository's mirror that took no snapshot and no
	// checkout this long goes (rebuilding one ships the repository's whole
	// history again, so only pressure takes one sooner).
	mirrorMaxAge = 14 * 24 * time.Hour
	// jobRecordMaxAge: an attempt's runtime directory (its log and result,
	// which a coordinator restarted meanwhile reads) goes this long after
	// the job ended.
	jobRecordMaxAge = 7 * 24 * time.Hour
	// canaryMaxAge: a staged build a canary job fetched goes this long after.
	canaryMaxAge = 7 * 24 * time.Hour
	// orphanGrace: a stopped Takt container, or one created but never
	// started, is an orphan after this long (a job starting has one briefly).
	orphanGrace = time.Hour
	// networkGrace: a Docker network of a job's that no container has been
	// on goes this long after it was made: a day, since it takes no disk
	// and a long job may make one before it uses it.
	networkGrace = 24 * time.Hour
	// recentlyUsed protects what was used this recently, even under
	// pressure (tidyItem's spent and young say what it doesn't): a job that
	// is starting may be about to use it. What a
	// running job uses is protected by its mounts and locks, however old.
	recentlyUsed = 10 * time.Minute
	// reportFreedOver: a pass that frees more than this tells the
	// coordinator, which shows it in the dashboard's event log.
	reportFreedOver = 5 << 30
	// reportShortEvery: a disk Takt can't get back within budget is
	// reported at most this often.
	reportShortEvery = 6 * time.Hour
)

// pressureAges: what is pruned by age rather than item by item (Docker's
// build cache) goes under pressure in
// these steps, each placed in the pass's least-recently-used order by its
// age, so it goes after older things of other kinds and before newer ones.
var pressureAges = []time.Duration{7 * 24 * time.Hour, 24 * time.Hour, 6 * time.Hour, time.Hour, recentlyUsed}

// keepFreePercent is how much of each disk Takt writes to stays free; tests
// change it.
var keepFreePercent = uint64(paths.KeepFreePercent)

// What a pass freed, by kind, in the order the event names them.
const (
	tidyBuildCache = "Docker's shared build cache"
	// tidyVMBuildCache is the build cache in a VM Takt owns: all Takt's,
	// so it goes by the rules like any of Takt's own things.
	tidyVMBuildCache = "build caches"
	tidyImages       = "images"
	tidyOrphans      = "leftover containers and volumes"
	tidyCaches       = "project caches"
	tidyVMImages     = "VM images"
	tidyCheckouts    = "job checkouts"
	tidyMirrors      = "repository mirrors"
	tidyCanaries     = "canary builds"
)

var tidyKinds = []string{tidyCheckouts, tidyMirrors, tidyImages, tidyOrphans, tidyCaches, tidyVMImages, tidyVMBuildCache, tidyCanaries, tidyBuildCache}

// tidyDisk is one disk Takt writes to: its free space and size, and how
// much of it Takt's own files take (0 when not measured).
type tidyDisk struct {
	name             string
	free, size, takt uint64
	stat             func() (free, size uint64, ok bool)
}

func (d *tidyDisk) refresh() {
	if d == nil || d.stat == nil {
		return
	}
	if free, size, ok := d.stat(); ok {
		d.free, d.size = free, size
	}
}

// short says whether the disk has less than keepFreePercent free.
func (d *tidyDisk) short() bool { return d.below(keepFreePercent) }

// below says whether the disk has less than pct percent free.
func (d *tidyDisk) below(pct uint64) bool {
	return d != nil && d.size > 0 && d.free*100 < d.size*pct
}

// over says whether the disk is under pressure: short of free space, or
// with Takt's own files over their share of it.
func (d *tidyDisk) over() bool {
	return d.short() || (d != nil && d.size > 0 && d.takt*100 > d.size*maxTaktPercent)
}

// tidyItem is one thing a pass may remove.
type tidyItem struct {
	path    string    // directory covered by the worker storage estimate, if any
	what    string    // for the log: "takt/app:3f2a", "~/.cache/takt/cache/app/cargo-target"
	kind    string    // one of tidyKinds
	disk    *tidyDisk // the disk removing it frees
	used    time.Time // its last use: under pressure the oldest go first
	expired bool      // past its age rule, or orphaned: it goes on every pass
	// shared: it isn't only Takt's (Docker's build cache), so it goes only
	// when its disk is short of free space, not for Takt's share.
	shared bool
	// spent: a finished job left it and nobody needs it any more, so it goes
	// before what could still be of use.
	spent bool
	// young: used within recentlyUsed, so it goes only when its disk is so
	// short that no job could start.
	young  bool
	bytes  uint64 // its size when known, else 0
	remove func(context.Context) error
	// trim, when set, takes the place of remove: it removes part of the
	// item, and says what it freed and the line for the log ("" when it
	// had nothing to do). It runs in a pass's first round only.
	trim func(context.Context) (freed uint64, line string, err error)
}

// errInUse: an item's remove found a job using it, and left it.
var errInUse = errors.New("in use")

// due says whether the item goes now.
func (it tidyItem) due() bool {
	if it.expired {
		return true
	}
	if it.young {
		return it.disk.below(leastFreePercent())
	}
	if it.shared {
		return it.disk.short()
	}
	return it.disk.over()
}

// tidyStep lists a kind's items.
type tidyStep struct {
	name string
	list func(context.Context) []tidyItem
}

// tidyReport is what a pass freed, by kind.
type tidyReport struct {
	Freed map[string]uint64 `json:"freed"`
	// Pressure: the pass removed something still within its age, to bring
	// a disk back within budget.
	Pressure bool `json:"pressure,omitempty"`
	// Short says which disks are still short of free space after the pass:
	// "the cache disk has 3% free".
	Short []string `json:"short,omitempty"`
	// Unknown names the directories in the cache dir that aren't Takt's,
	// which the pass leaves alone.
	Unknown []string `json:"unknown,omitempty"`
	// DiskFree and DiskSize are Docker's disk after the pass, which a VM's
	// pass reports to its host (takt worker tidy-disk --vm).
	DiskFree uint64 `json:"disk_free,omitempty"`
	DiskSize uint64 `json:"disk_size,omitempty"`
}

func (r *tidyReport) add(kind string, n uint64) {
	if r.Freed == nil {
		r.Freed = map[string]uint64{}
	}
	r.Freed[kind] += n
}

func (r tidyReport) total() uint64 {
	var t uint64
	for _, n := range r.Freed {
		t += n
	}
	return t
}

func (r *tidyReport) merge(o tidyReport) {
	for k, n := range o.Freed {
		r.add(k, n)
	}
	r.Pressure = r.Pressure || o.Pressure
	r.Short = append(r.Short, o.Short...)
	r.Unknown = append(r.Unknown, o.Unknown...)
}

// message is the event's text: "freed 38 GB on flow: old images and
// project caches", or, when the disk was under pressure, "freed 38 GB on
// flow to make room: job checkouts and Docker's shared build cache"; then
// any disk still short, and what in the cache dir isn't Takt's.
func (r tidyReport) message(machine string) string {
	var kinds []string
	for _, k := range tidyKinds {
		if r.Freed[k] > 0 {
			kinds = append(kinds, k)
		}
	}
	what := ""
	switch len(kinds) {
	case 0:
	case 1:
		what = kinds[0]
	default:
		what = strings.Join(kinds[:len(kinds)-1], ", ") + " and " + kinds[len(kinds)-1]
	}
	gb := (r.total() + 1<<29) >> 30
	msg := fmt.Sprintf("freed %d GB on %s", gb, machine)
	switch {
	case what != "" && r.Pressure:
		msg += " to make room: " + what
	case what != "":
		msg += ": old " + what
	}
	if len(r.Short) > 0 {
		msg += "; " + strings.Join(r.Short, ", ")
	}
	if len(r.Unknown) > 0 {
		msg += "; not Takt's, left alone in its cache dir: " + strings.Join(r.Unknown, ", ")
	}
	return msg
}

// maxTidyRounds: a pass lists again while a disk is still under pressure
// and its last round removed something (a mirror can go only once its
// checkouts have), at most this many times.
const maxTidyRounds = 3

// runTidy lists every step's items and goes through them all, those
// finished jobs left first, then least recently used first, whatever their
// kind. Expired items always go; the
// others only while their disk is under pressure, so the pass stops
// evicting once the disk is back within budget.
func runTidy(ctx context.Context, steps []tidyStep, log io.Writer) tidyReport {
	var rep tidyReport
	tried := map[string]bool{} // each item at most once a pass
	for round := 0; round < maxTidyRounds; round++ {
		var items []tidyItem
		for _, st := range steps {
			for _, it := range st.list(ctx) {
				if (it.trim != nil && round > 0) || tried[it.what] {
					continue
				}
				items = append(items, it)
			}
		}
		sort.SliceStable(items, func(i, j int) bool {
			if items[i].spent != items[j].spent {
				return items[i].spent
			}
			return items[i].used.Before(items[j].used)
		})
		removed := false
		for _, it := range items {
			if ctx.Err() != nil {
				return rep
			}
			if it.disk.refresh(); !it.due() {
				continue
			}
			tried[it.what] = true
			var before uint64
			if it.disk != nil {
				before = it.disk.free
			}
			freed, line := it.bytes, ""
			var err error
			if it.trim != nil {
				freed, line, err = it.trim(ctx)
			} else {
				err = it.remove(ctx)
			}
			if errors.Is(err, errInUse) {
				continue
			}
			if err != nil {
				if it.trim == nil {
					fmt.Fprintf(log, "takt: could not remove %s: %s\n", it.what, lastLines(err.Error(), 1))
					continue
				}
				fmt.Fprintf(log, "takt: could not trim %s: %s\n", it.what, lastLines(err.Error(), 1))
			}
			it.disk.refresh()
			if it.trim == nil && it.disk != nil && it.disk.free > before && it.disk.free-before > freed {
				freed = it.disk.free - before
			}
			if it.disk != nil {
				it.disk.takt -= min(freed, it.disk.takt)
			}
			if it.trim != nil && line == "" && freed == 0 {
				continue // nothing to trim
			}
			removed = true
			rep.add(it.kind, freed)
			if !it.expired {
				rep.Pressure = true
			}
			why := "unused for long"
			if !it.expired {
				why = "to free space on " + it.disk.name
			}
			switch {
			case it.trim != nil:
				if line != "" {
					fmt.Fprintf(log, "takt: %s\n", line)
				}
			case it.used.IsZero():
				fmt.Fprintf(log, "takt: removed %s (%s)\n", it.what, why)
			default:
				fmt.Fprintf(log, "takt: removed %s (last used %s, %s)\n", it.what, it.used.Format("Jan 2 15:04"), why)
			}
		}
		if !removed || !anyOver(items) {
			break
		}
	}
	return rep
}

// anyOver says whether any of the items' disks is still under pressure.
func anyOver(items []tidyItem) bool {
	for _, it := range items {
		if it.disk.over() {
			return true
		}
	}
	return false
}

// shortNote says how short d is: "the cache disk has 3% free", or "" when
// it has keepFreePercent free.
func shortNote(d *tidyDisk) string {
	if d.refresh(); !d.short() {
		return ""
	}
	return fmt.Sprintf("%s has %d%% free", d.name, d.free*100/d.size)
}

// reportTidy tells the coordinator when a pass freed a lot, and, at most
// every reportShortEvery, when a disk is still short after one.
func reportTidy(ctx context.Context, machine string, rep tidyReport) {
	if ReportEvent == nil {
		return
	}
	mark := filepath.Join(cacheRoot(), shortReportMark)
	short := len(rep.Short) > 0 && time.Since(lastUsed(mark)) > reportShortEvery
	if rep.total() <= reportFreedOver && !short {
		return
	}
	if len(rep.Short) > 0 {
		markUsed(mark)
	}
	_ = ReportEvent(ctx, "disk", rep.message(machine))
}

// shortReportMark is the file in the cache dir whose time is when a pass last
// reported a disk still short. A file, since each job is a process of its own
// and runs a pass when the disk is short: a time kept in memory let every one
// of them report it.
const shortReportMark = ".short-reported"

// markUsed records that a job used something now, in a marker file: Docker
// keeps no last use of images, and atime is often off.
func markUsed(path string) {
	now := time.Now()
	if err := os.Chtimes(path, now, now); err == nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	if f, err := os.Create(path); err == nil {
		_ = f.Close()
	}
}

// lastUsed is when markUsed last marked path, or the zero time.
func lastUsed(path string) time.Time {
	if info, err := os.Stat(path); err == nil {
		return info.ModTime()
	}
	return time.Time{}
}

func latest(ts ...time.Time) time.Time {
	var out time.Time
	for _, t := range ts {
		if t.After(out) {
			out = t
		}
	}
	return out
}

// tidyMachineName names this machine in the event.
func tidyMachineName() string {
	if cfg, err := loadLinkConfig(); err == nil && cfg.Name != "" {
		return cfg.Name
	}
	h, _ := os.Hostname()
	return strings.Split(h, ".")[0]
}

// cargoTargetName is the nth cargo target dir of a project: cargo-target,
// cargo-target.2, cargo-target.3, ...
func cargoTargetName(n int) string {
	if n <= 1 {
		return cargoTarget
	}
	return cargoTarget + "." + strconv.Itoa(n)
}

// isCargoTarget says whether a name in a project's cache dir is one of its
// cargo target dirs, and whether it is a spare one (not the first).
func isCargoTarget(name string) (ok, spare bool) {
	if name == cargoTarget {
		return true, false
	}
	n, err := strconv.Atoi(strings.TrimPrefix(name, cargoTarget+"."))
	ok = err == nil && n > 1 && name == cargoTargetName(n)
	return ok, ok
}

// cargoTargets are the cargo target dirs in a project's cache dir.
func cargoTargets(cacheDir string) []string {
	var out []string
	entries, _ := os.ReadDir(cacheDir)
	for _, en := range entries {
		if ok, _ := isCargoTarget(en.Name()); ok && en.IsDir() {
			out = append(out, en.Name())
		}
	}
	return out
}

// cargoTargetCap is how much one cargo target dir may take on a disk of
// diskSize bytes (0 when unknown).
func cargoTargetCap(diskSize uint64) uint64 {
	limit := uint64(cargoTargetMax)
	if part := diskSize / 100 * cargoTargetMaxPercent; diskSize > 0 && part < limit {
		limit = part
	}
	return limit
}

// cargoTargetLock is the lock of the cargo target dirs in a project's cache dir.
func cargoTargetLock(cacheDir string) string { return filepath.Join(cacheDir, cargoTargetLockName) }
