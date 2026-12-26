//go:build !windows

package worker

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/filelock"
)

// item frees n GB of d when removed and records it in removed.
func fakeItem(name string, d *tidyDisk, n uint64, age time.Duration, expired bool, removed *[]string) tidyItem {
	return tidyItem{what: name, kind: tidyCaches, disk: d, used: time.Now().Add(-age), expired: expired,
		remove: func(context.Context) error {
			*removed = append(*removed, name)
			d.free += n * gb
			return nil
		}}
}

func steps(lists ...[]tidyItem) []tidyStep {
	var out []tidyStep
	for _, l := range lists {
		l := l
		out = append(out, tidyStep{list: func(context.Context) []tidyItem { return l }})
	}
	return out
}

// Under pressure everything goes in one order, least recently used first
// whatever its kind, and stops as soon as the disk is back within budget;
// expired things go anyway.
func TestTidyGoesLeastRecentlyUsedFirstAcrossKindsAndStopsOnceUnderBudget(t *testing.T) {
	d := fakeDisk(5*gb, 100*gb, 0) // 5% free: short of 15%
	var removed []string
	rep := runTidy(context.Background(), steps(
		[]tidyItem{
			fakeItem("checkout, recent", d, 2, time.Hour*5, false, &removed),
			fakeItem("checkout, older", d, 2, time.Hour*30, false, &removed),
		},
		[]tidyItem{
			fakeItem("image b", d, 3, 2*24*time.Hour, false, &removed),
			fakeItem("image a", d, 3, 3*24*time.Hour, false, &removed),
		},
		[]tidyItem{
			fakeItem("cache, still fresh", d, 10, 4*time.Hour, false, &removed),
			fakeItem("cache, a month unused", d, 1, 30*24*time.Hour, true, &removed),
		},
	), &bytes.Buffer{})
	// 5 + 1 = 6, + 3 = 9, + 3 = 12, + 2 = 14, + 2 = 16: within budget; the
	// fresh cache, the most recently used of all, stays.
	want := []string{"cache, a month unused", "image a", "image b", "checkout, older", "checkout, recent"}
	if !slices.Equal(removed, want) {
		t.Fatalf("removed %v, want %v", removed, want)
	}
	if rep.total() != 11*gb || !rep.Pressure {
		t.Errorf("reported %d GB freed, pressure %v", rep.total()/gb, rep.Pressure)
	}
}

// A pass lists again while the disk is still under pressure, so what can
// go only once something else went (a mirror after its checkouts) goes in
// the same pass; a remove that fails isn't tried again in it.
func TestTidyListsAgainWhatTheFirstRoundFreed(t *testing.T) {
	d := fakeDisk(5*gb, 100*gb, 0)
	var removed []string
	checkoutGone := false
	failures := 0
	rep := runTidy(context.Background(), []tidyStep{
		{list: func(context.Context) []tidyItem {
			if checkoutGone {
				return nil
			}
			it := fakeItem("checkout", d, 2, time.Hour, false, &removed)
			rm := it.remove
			it.remove = func(ctx context.Context) error { checkoutGone = true; return rm(ctx) }
			return []tidyItem{it}
		}},
		{list: func(context.Context) []tidyItem {
			if !checkoutGone {
				return nil // a mirror with a checkout left stays
			}
			return []tidyItem{fakeItem("mirror", d, 4, 48*time.Hour, false, &removed)}
		}},
		{list: func(context.Context) []tidyItem {
			return []tidyItem{{what: "stuck", disk: d, used: time.Now().Add(-90 * 24 * time.Hour), expired: true,
				remove: func(context.Context) error { failures++; return errors.New("busy") }}}
		}},
	}, &bytes.Buffer{})
	if !slices.Equal(removed, []string{"checkout", "mirror"}) || rep.total() != 6*gb {
		t.Fatalf("removed %v, freed %d GB", removed, rep.total()/gb)
	}
	if failures != 1 {
		t.Errorf("tried a failing remove %d times", failures)
	}
}

// With room to spare only expired things go.
func TestTidyWithRoomRemovesOnlyExpired(t *testing.T) {
	d := fakeDisk(50*gb, 100*gb, 10*gb)
	var removed []string
	runTidy(context.Background(), steps([]tidyItem{
		fakeItem("old", d, 1, 20*24*time.Hour, true, &removed),
		fakeItem("young", d, 1, 4*time.Hour, false, &removed),
	}), &bytes.Buffer{})
	if !slices.Equal(removed, []string{"old"}) {
		t.Fatalf("removed %v", removed)
	}
}

// Takt's files over a quarter of the disk count as pressure even with
// plenty free, until enough of them go.
func TestTidyKeepsTaktWithinItsShareOfTheDisk(t *testing.T) {
	d := fakeDisk(60*gb, 100*gb, 30*gb)
	var removed []string
	runTidy(context.Background(), steps([]tidyItem{
		fakeItem("oldest", d, 3, 9*24*time.Hour, false, &removed),
		fakeItem("older", d, 3, 8*24*time.Hour, false, &removed),
		fakeItem("newest", d, 3, 5*time.Hour, false, &removed),
	}), &bytes.Buffer{})
	if !slices.Equal(removed, []string{"oldest", "older"}) {
		t.Fatalf("removed %v (Takt now takes %d GB)", removed, d.takt/gb)
	}
}

func TestTidyReportsLargePassesToTheCoordinator(t *testing.T) {
	var events []string
	old := ReportEvent
	ReportEvent = func(_ context.Context, kind, text string) error {
		events = append(events, kind+": "+text)
		return nil
	}
	defer func() { ReportEvent = old }()

	root := t.TempDir()
	t.Setenv("TAKT_CACHE_DIR", root)

	rep := tidyReport{Pressure: true}
	rep.add(tidyImages, 8*gb)
	rep.add(tidyBuildCache, 30*gb)
	reportTidy(context.Background(), "flow", rep)
	aged := tidyReport{}
	aged.add(tidyImages, 6*gb)
	reportTidy(context.Background(), "flow", aged)
	small := tidyReport{}
	small.add(tidyCaches, 4*gb)
	reportTidy(context.Background(), "flow", small)
	// A disk still short after a pass is reported however little it
	// freed, at most every few hours, with what isn't Takt's.
	short := tidyReport{Pressure: true, Short: []string{"the cache disk has 3% free"}, Unknown: []string{"pg-data", "venv"}}
	short.add(tidyCaches, gb)
	reportTidy(context.Background(), "flow", short)
	reportTidy(context.Background(), "flow", short)
	want := []string{
		"disk: freed 38 GB on flow to make room: images and Docker's shared build cache",
		"disk: freed 6 GB on flow: old images",
		"disk: freed 1 GB on flow to make room: project caches; the cache disk has 3% free; not Takt's, left alone in its cache dir: pg-data, venv",
	}
	if !slices.Equal(events, want) {
		t.Fatalf("events %q", events)
	}
	// Each job is a process of its own, so what limits it is on disk.
	mark := filepath.Join(root, shortReportMark)
	if lastUsed(mark).IsZero() {
		t.Fatal("the report left nothing for the next job's process to see")
	}
	ago := time.Now().Add(-reportShortEvery - time.Minute)
	if err := os.Chtimes(mark, ago, ago); err != nil {
		t.Fatal(err)
	}
	if reportTidy(context.Background(), "flow", short); len(events) != len(want)+1 {
		t.Fatalf("a disk still short hours later wasn't reported again: %q", events)
	}
	three := tidyReport{}
	three.add(tidyVMImages, gb)
	three.add(tidyOrphans, gb)
	three.add(tidyCaches, gb)
	if got := three.message("m"); got != "freed 3 GB on m: old leftover containers and volumes, project caches and VM images" {
		t.Errorf("message %q", got)
	}
}

// --- Docker, faked ----------------------------------------------------------

type fakeDocker struct {
	images     []dImage
	containers []dContainer
	volumes    []dVolume
	networks   []dNetwork
	removed    []string
}

func (f *fakeDocker) Images(context.Context) ([]dImage, error)         { return f.images, nil }
func (f *fakeDocker) Containers(context.Context) ([]dContainer, error) { return f.containers, nil }
func (f *fakeDocker) Volumes(context.Context) ([]dVolume, error)       { return f.volumes, nil }
func (f *fakeDocker) PruneBuildCache(_ context.Context, d time.Duration) error {
	f.removed = append(f.removed, "build cache "+d.String())
	return nil
}
func (f *fakeDocker) RemoveImage(_ context.Context, ref string) error {
	f.removed = append(f.removed, "image "+ref)
	return nil
}
func (f *fakeDocker) RemoveContainer(_ context.Context, id string) error {
	f.removed = append(f.removed, "container "+id)
	return nil
}
func (f *fakeDocker) RemoveVolume(_ context.Context, name string) error {
	f.removed = append(f.removed, "volume "+name)
	return nil
}
func (f *fakeDocker) Networks(context.Context) ([]dNetwork, error) { return f.networks, nil }
func (f *fakeDocker) RemoveNetwork(_ context.Context, id string) error {
	f.removed = append(f.removed, "network "+id)
	return nil
}
func (f *fakeDocker) TaktBytes(context.Context) uint64 { return 0 }

func TestImagesTidyOnlyTaktsAndKeepEachProjectsNewest(t *testing.T) {
	now := time.Now()
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	day := 24 * time.Hour
	imgs := []dImage{
		{ID: "sha256:ruby", Tags: []string{"ruby:3.3"}, Created: ago(300 * day)},
		{ID: "sha256:mine", Tags: []string{"myapp:dev", "takt/app:shared"}, Created: ago(30 * day)}, // the user's name stays; Takt's goes
		{ID: "sha256:new", Tags: []string{"takt/app:new"}, Created: ago(20 * day)},
		{ID: "sha256:week", Tags: []string{"takt/app:week"}, Created: ago(10 * day)},
		{ID: "sha256:fresh", Tags: []string{"takt/app:fresh"}, Created: ago(3 * day)},
		{ID: "sha256:running", Tags: []string{"takt/app:running"}, Created: ago(40 * day)},
		{ID: "sha256:other", Tags: []string{"takt/other:only"}, Created: ago(90 * day)},
		{ID: "sha256:u1", Tags: []string{"takt-user:gonebase"}, Created: ago(1 * day), Labels: map[string]string{"takt.base": "sha256:deleted"}},
		{ID: "sha256:u2", Tags: []string{"takt-user:onruby"}, Created: ago(1 * day), Labels: map[string]string{"takt.base": "sha256:ruby"}},
		{ID: "sha256:u3", Tags: []string{"takt-user:onweek"}, Created: ago(1 * day), Labels: map[string]string{"takt.base": "sha256:week"}},
		{ID: "sha256:u5", Tags: []string{"takt-user:idle"}, Created: ago(9 * day), Labels: map[string]string{"takt.base": "sha256:new"}},
		{ID: "sha256:pull", Tags: []string{"127.0.0.1:41234/takt/app:abc-amd64"}, Created: ago(1 * day)},
		{ID: "sha256:dangling", Labels: map[string]string{"takt.repo": "app"}, Created: ago(1 * day)},
		{ID: "sha256:foreign-dangling", Created: ago(100 * day)},
	}
	ctrs := []dContainer{{ID: "c1", State: "running", ImageID: "sha256:running"}}
	// "new" was used 5 hours ago by a job, by its marker: the project's newest,
	// which goes only under pressure, as does other's only image.
	marker := func(id string) time.Time {
		if id == "sha256:new" {
			return ago(time.Hour * 5)
		}
		return time.Time{}
	}
	items := planImages(imgs, ctrs, now, marker, func(ref, what string, used time.Time, expired bool) tidyItem {
		return tidyItem{what: what, used: used, expired: expired}
	})
	got := names(items)
	want := map[string]bool{
		"takt/app:shared":                    true,  // a month unused
		"takt/app:week":                      true,  // ten days
		"takt/app:fresh":                     false, // within its week: only under pressure
		"takt/app:new":                       false,
		"takt/other:only":                    false,
		"takt-user:gonebase":                 true,
		"takt-user:onweek":                   true,  // its base goes on this pass
		"takt-user:onruby":                   false, // its base is here: only under pressure
		"takt-user:idle":                     true,
		"127.0.0.1:41234/takt/app:abc-amd64": true,
		"untagged Takt image dangling":       true,
	}
	for k, v := range want {
		if e, ok := got[k]; !ok || e != v {
			t.Errorf("%s: listed %v expired %v, want expired %v", k, ok, e, v)
		}
	}
	for k := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("listed %s, which must stay", k) // ruby, myapp, running
		}
	}
}

func TestContainersAndVolumesTidyOnlyTaktOrphans(t *testing.T) {
	now := time.Now()
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	f := &fakeDocker{
		containers: []dContainer{
			{ID: "job-exited", State: "exited", Labels: map[string]string{"takt.job": "j1"}, Created: ago(5 * time.Hour), Finished: ago(2 * time.Hour)},
			{ID: "job-just-exited", State: "exited", Labels: map[string]string{"takt.job": "j2"}, Created: ago(5 * time.Hour), Finished: ago(time.Minute)},
			{ID: "job-running", State: "running", Labels: map[string]string{"takt.job": "j3"}, Created: ago(9 * time.Hour), Volumes: []string{"takt-app-cache"}},
			{ID: "job-created", State: "created", Labels: map[string]string{"takt.job": "j4"}, Created: ago(3 * time.Hour)},
			{ID: "sidecar", State: "exited", Labels: map[string]string{"com.docker.compose.project": "takt-20261130-101010-abcd1234-r1"}, Finished: ago(3 * time.Hour)},
			{ID: "users-own", State: "exited", Labels: map[string]string{"takt.repo": "app"}, Finished: ago(30 * time.Hour)}, // image labels, not a job's
			{ID: "users-compose", State: "exited", Labels: map[string]string{"com.docker.compose.project": "takt-dev"}, Finished: ago(30 * time.Hour)},
		},
		volumes: []dVolume{
			{Name: "takt-app-cache", Created: ago(50 * time.Hour)}, // mounted
			{Name: "takt-20261130-101010-abcd1234-r1_pgdata", Labels: map[string]string{"com.docker.compose.project": "takt-20261130-101010-abcd1234-r1"}, Created: ago(3 * time.Hour)},
			{Name: "takt-dev_pgdata", Labels: map[string]string{"com.docker.compose.project": "takt-dev"}, Created: ago(300 * time.Hour)},
			{Name: "mydata", Created: ago(300 * time.Hour)},
			{Name: "takt-app-vol-root-.cache", Created: ago(300 * time.Hour)}, // a project cache
			{Name: "takt-fresh-cache", Created: ago(time.Minute)},
		},
	}
	e := &tidyEnv{now: now, root: t.TempDir(), docker: f}
	gotC := names(e.containerItems(context.Background()))
	wantC := []string{"stopped job container job-exited", "stopped job container job-created", "stopped job container sidecar"}
	if len(gotC) != len(wantC) {
		t.Errorf("containers %v, want %v", gotC, wantC)
	}
	for _, w := range wantC {
		if !gotC[w] {
			t.Errorf("container %q not listed as an orphan: %v", w, gotC)
		}
	}
	gotV := names(e.orphanVolumeItems(context.Background()))
	wantV := []string{"volume takt-20261130-101010-abcd1234-r1_pgdata"}
	if len(gotV) != len(wantV) {
		t.Errorf("volumes %v, want %v", gotV, wantV)
	}
	for _, w := range wantV {
		if !gotV[w] {
			t.Errorf("volume %q not listed as an orphan: %v", w, gotV)
		}
	}
}

func TestProjectCachesGoByAgeOrUnderPressure(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	mk := func(rel string, age time.Duration) string {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Join(p, "deep"), 0o755); err != nil {
			t.Fatal(err)
		}
		at := now.Add(-age)
		_ = os.Chtimes(p, at, at)
		return p
	}
	day := 24 * time.Hour
	month := mk("cache/app/cache", 30*day)
	target := mk("cache/app/cargo-target", 5*time.Hour)
	week := mk("cache/lib/cache", 7*day)
	recent := mk("cache/lib/cargo-registry", 5*time.Minute)
	mounted := mk("cache/web/cache", 20*day)
	checkout := mk("worktrees/app/job-1", 50*day) // not a cache
	f := &fakeDocker{
		containers: []dContainer{{ID: "c", State: "running", Binds: []string{mounted}}},
		volumes: []dVolume{
			{Name: "takt-lib-vol-opt-sdk", Created: now.Add(-60 * day)}, // lib was used a week ago
			{Name: "takt-gone-vol-opt-sdk", Created: now.Add(-60 * day)},
			{Name: "takt-x-vol-y", Labels: map[string]string{"takt.cache": "volume", "takt.project": "web"}, Created: now.Add(-60 * day)},
		},
	}
	f.containers[0].Volumes = []string{"takt-x-vol-y"}
	e := &tidyEnv{now: now, root: root, docker: f}
	got := names(e.cacheItems(context.Background()))
	want := map[string]bool{month: true, week: false, target: false, "volume takt-gone-vol-opt-sdk": true}
	for k, v := range want {
		if e, ok := got[k]; !ok || e != v {
			t.Errorf("%s: listed %v expired %v, want expired %v", k, ok, e, v)
		}
	}
	// lib's image volume counts as used when lib's caches were: five minutes ago.
	for _, kept := range []string{recent, mounted, checkout, "volume takt-x-vol-y", "volume takt-lib-vol-opt-sdk"} {
		if _, ok := got[kept]; ok {
			t.Errorf("listed %s, which must stay", kept)
		}
	}
	// A pass with room removes only the expired ones.
	e.cacheDisk = fakeDisk(50*gb, 100*gb, 0)
	runTidy(context.Background(), []tidyStep{{list: e.cacheItems}}, &bytes.Buffer{})
	if _, err := os.Stat(month); !os.IsNotExist(err) {
		t.Errorf("%s not removed", month)
	}
	for _, p := range []string{target, week, recent, mounted, checkout} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("removed %s", p)
		}
	}
	if !slices.Contains(f.removed, "volume takt-gone-vol-opt-sdk") || slices.Contains(f.removed, "volume takt-lib-vol-opt-sdk") {
		t.Errorf("volumes removed: %v", f.removed)
	}
}

// Docker's build cache is shared, so a pass prunes it only when the disk
// is short of free space, not for Takt's share, which it isn't part of;
// then it goes by age in the same order as everything else. In a VM Takt
// owns it is all Takt's, and what a week hasn't used always goes.
func TestSharedBuildCacheGoesOnlyForFreeSpace(t *testing.T) {
	for _, c := range []struct {
		free, takt uint64
		ownedVM    bool
		want       []string
	}{
		// 10 + 3 (unused a week) + 1 (the VM image, 2 days) + 3 (a day): 17.
		{10, 0, false, []string{"build cache 168h0m0s", "VM image", "build cache 24h0m0s"}},
		{50, 30, false, []string{"VM image"}}, // over Takt's share, with room
		{50, 0, false, nil},                   // room: nothing within its age goes
		{50, 0, true, []string{"build cache 168h0m0s"}},
	} {
		d := fakeDisk(c.free*gb, 100*gb, c.takt*gb)
		f := &fakeDocker{}
		e := &tidyEnv{now: time.Now(), root: t.TempDir(), docker: &pruneFreer{fakeDocker: f, d: d}, cacheDisk: d, dockerDisk: d, ownedVM: c.ownedVM}
		e.vmImages = func(e *tidyEnv, _ context.Context) []tidyItem {
			return []tidyItem{{what: "VM image", disk: d, used: time.Now().Add(-48 * time.Hour), remove: func(context.Context) error {
				f.removed = append(f.removed, "VM image")
				d.free += gb
				return nil
			}}}
		}
		runTidy(context.Background(), e.steps(), &bytes.Buffer{})
		if !slices.Equal(f.removed, c.want) {
			t.Errorf("%d GB free: removed %v, want %v", c.free, f.removed, c.want)
		}
	}
}

// The budget counts only what the policy may remove (job checkouts and
// mirrors too): not the registry, a VM image the machine needs, nor what
// isn't Takt's.
func TestTaktsShareCountsOnlyWhatThePolicyCanRemove(t *testing.T) {
	root := t.TempDir()
	write := func(rel string, n int) {
		p := filepath.Join(root, rel)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, bytes.Repeat([]byte{1}, n), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("registry/blobs/sha256/x", 4<<20)
	write("mirrors/app.git/objects/pack/p", 4<<20)
	write("worktrees/app/job/file", 4<<20)
	write("cache/app/cache/npm/blob", 1<<20)
	write("canary/takt-1.2.3", 1<<20)
	write("someones-db/data", 4<<20) // not Takt's
	d := fakeDisk(50*gb, 100*gb, 0)
	e := &tidyEnv{now: time.Now(), root: root, cacheDisk: d}
	e.vmImages = func(e *tidyEnv, _ context.Context) []tidyItem {
		return []tidyItem{{what: "old VM image", disk: d, bytes: 2 << 20}} // a needed one is never listed
	}
	e.measure(context.Background())
	var want uint64 = 2 << 20
	for _, dir := range []string{"cache", "worktrees", "mirrors", "canary"} {
		want += dirBytes(filepath.Join(root, dir))
	}
	if d.takt != want || want < 12<<20 || want > 13<<20 {
		t.Fatalf("Takt's share %d, want %d: only the checkouts, mirrors, caches, canary builds and the VM image it may drop", d.takt, want)
	}
}

type pruneFreer struct {
	*fakeDocker
	d *tidyDisk
}

func (p *pruneFreer) PruneBuildCache(ctx context.Context, age time.Duration) error {
	p.d.free += 3 * gb
	return p.fakeDocker.PruneBuildCache(ctx, age)
}

// A busy worker's disk, in the proportions of one seen 98% full (a unit
// stands for a GB): its project caches, checkouts and mirrors all used in
// the last few hours or days, a mirror no job used for days, a pile of
// canary builds, and a directory that isn't Takt's. A pass gets
// it back to keepFreePercent free from what is Takt's, least recently used
// first, and under sustained pressure takes everything of Takt's but what
// a job uses or used minutes ago.
func TestAFullDiskGetsBackWithinBudgetFromWhatIsTakts(t *testing.T) {
	const unit = 64 << 10
	root, jobs := t.TempDir(), t.TempDir()
	now := time.Now()
	day := 24 * time.Hour
	at := func(p string, age time.Duration) {
		ts := now.Add(-age)
		_ = os.Chtimes(p, ts, ts)
	}
	fill := func(rel string, units int, age time.Duration) string {
		dir := filepath.Join(root, rel)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "data"), bytes.Repeat([]byte{7}, units*unit), 0o644); err != nil {
			t.Fatal(err)
		}
		at(dir, age)
		return dir
	}
	// job records the end of a job's attempt, or its start when it runs.
	job := func(id string, ended time.Duration, running bool) {
		rec := filepath.Join(jobs, id+"-r0")
		_ = os.MkdirAll(rec, 0o755)
		if !running {
			_ = os.WriteFile(filepath.Join(rec, letGoFile), nil, 0o600)
			_ = os.WriteFile(filepath.Join(rec, "result.json"), []byte(`{"exit_code":0}`), 0o600)
			at(filepath.Join(rec, "result.json"), ended)
		}
		at(rec, ended)
	}
	mirror := func(id string, units int, age time.Duration) string {
		dir := fill("mirrors/"+id+".git/objects/pack", units, age)
		for p := dir; p != filepath.Join(root, "mirrors"); p = filepath.Dir(p) {
			at(p, age)
		}
		return filepath.Dir(filepath.Dir(dir))
	}

	busyTarget := fill("cache/busy-1/cargo-target", 40, 2*time.Hour) // under its cap, a tenth of the disk
	_ = os.WriteFile(filepath.Join(root, "cache/busy-1", cargoTargetLockName), nil, 0o644)
	idleTarget := fill("cache/idle-1/cargo-target", 30, 40*time.Minute)
	mountedTarget := fill("cache/mounted-1/cargo-target", 30, 3*time.Hour)
	freshTarget := fill("cache/fresh-1/cargo-target", 30, 5*time.Minute)
	ended := fill("worktrees/app-1/20261203-100000-aaaaaaaa", 40, 3*time.Hour)
	job("20261203-100000-aaaaaaaa", time.Hour, false)
	running := fill("worktrees/app-1/20261203-110000-bbbbbbbb", 20, 3*time.Hour)
	job("20261203-110000-bbbbbbbb", 3*time.Hour, true)
	endedLib := fill("worktrees/lib-1/20261203-090000-cccccccc", 28, 4*time.Hour)
	job("20261203-090000-cccccccc", 150*time.Minute, false)
	appMirror := mirror("app-1", 20, 30*time.Minute)
	libMirror := mirror("lib-1", 5, 2*time.Hour)
	oldMirror := mirror("old-1", 45, 3*day)
	canary := fill("canary", 0, day)
	_ = os.WriteFile(filepath.Join(canary, "takt-0.1.0+abc"), bytes.Repeat([]byte{7}, 2*unit), 0o755)
	at(filepath.Join(canary, "takt-0.1.0+abc"), day)
	_ = os.Remove(filepath.Join(canary, "data"))
	notTakts := fill("pg-data", 1, day)

	// 464 units with 12 free: what isn't Takt's takes what Takt's doesn't.
	size := uint64(464 * unit)
	others := size - 12*unit - dirBytes(root)
	d := &tidyDisk{name: "the cache disk", size: size}
	d.stat = func() (uint64, uint64, bool) { return size - others - dirBytes(root), size, true }
	d.refresh()
	f := &fakeDocker{containers: []dContainer{{ID: "job", State: "running", Binds: []string{mountedTarget}}}}
	e := &tidyEnv{now: now, root: root, jobs: jobs, docker: f, cacheDisk: d, dockerDisk: d}
	gone := func(p string) bool { _, err := os.Stat(p); return os.IsNotExist(err) }

	var log bytes.Buffer
	rep := runTidy(context.Background(), e.steps(), &log)
	if d.refresh(); d.short() {
		t.Fatalf("still short: %d of %d units free\n%s", d.free/unit, d.size/unit, log.String())
	}
	// The checkouts of finished jobs first, though the idle mirror (3 days)
	// and the canary build (a day) are older; then the disk is back within
	// budget.
	canaryBuild := filepath.Join(canary, "takt-0.1.0+abc")
	for _, p := range []string{endedLib, ended} {
		if !gone(p) {
			t.Errorf("%s stayed\n%s", p, log.String())
		}
	}
	for _, p := range []string{busyTarget, idleTarget, mountedTarget, freshTarget, running, appMirror, libMirror, oldMirror, canaryBuild, notTakts} {
		if gone(p) {
			t.Errorf("%s went, with the disk back within budget\n%s", p, log.String())
		}
	}
	if !rep.Pressure || rep.Freed[tidyCheckouts] == 0 {
		t.Errorf("report %+v", rep)
	}
	if got := unknownDirs(root); !slices.Equal(got, []string{"pg-data"}) {
		t.Errorf("not Takt's: %v", got)
	}

	// Under pressure that won't let up, everything of Takt's goes but what
	// a job uses (a running job's checkout, its mirror, a mounted cache)
	// and what was used minutes ago.
	defer func(p uint64) { keepFreePercent = p }(keepFreePercent)
	keepFreePercent = 99
	log.Reset()
	runTidy(context.Background(), e.steps(), &log)
	if !slices.Contains(f.removed, "build cache 168h0m0s") {
		t.Errorf("the shared build cache unused for a week wasn't pruned on a short disk: %v", f.removed)
	}
	for _, p := range []string{busyTarget, idleTarget, oldMirror, canaryBuild, libMirror} {
		if !gone(p) {
			t.Errorf("under pressure %s stayed\n%s", p, log.String())
		}
	}
	for _, p := range []string{mountedTarget, freshTarget, running, appMirror, notTakts} {
		if gone(p) {
			t.Errorf("under pressure %s went\n%s", p, log.String())
		}
	}
}

// A job holding its project's cargo target dir keeps it whole however
// hard the disk is pressed.
func TestUnderPressureACargoTargetAJobHoldsStays(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "cache", "app")
	target := filepath.Join(dir, cargoTarget)
	_ = os.MkdirAll(target, 0o755)
	at := time.Now().Add(-5 * time.Hour)
	_ = os.Chtimes(target, at, at)
	release, err := filelock.LockShared(cargoTargetLock(dir))
	if err != nil {
		t.Fatal(err)
	}
	e := &tidyEnv{now: time.Now(), root: root, cacheDisk: fakeDisk(1*gb, 100*gb, 0)}
	var log bytes.Buffer
	runTidy(context.Background(), e.steps(), &log)
	if _, err := os.Stat(target); err != nil || log.Len() > 0 {
		t.Fatalf("a target a job holds went (%v): %q", err, log.String())
	}
	release()
	runTidy(context.Background(), e.steps(), &log)
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("once free, the target stayed under pressure: %q", log.String())
	}
}

// A cargo target dir over its cap goes whole on any pass, with room or
// not, but never while a job holds it.
func TestACargoTargetOverItsCapGoesWhole(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "cache", "app")
	target := filepath.Join(dir, cargoTarget)
	under := filepath.Join(dir, cargoTargetName(2))
	for _, p := range []string{target, under} {
		_ = os.MkdirAll(p, 0o755)
		at := time.Now().Add(-time.Hour)
		_ = os.Chtimes(p, at, at)
	}
	// On a 100 GB disk the cap is 10 GB.
	e := &tidyEnv{now: time.Now(), root: root, cacheDisk: fakeDisk(90*gb, 100*gb, 0),
		sizes: map[string]uint64{target: 11 * gb, under: 9 * gb}}
	got := names(e.cacheItems(context.Background()))
	if over := target + " (over its cap of 10 GB)"; !got[over] || got[under] {
		t.Fatalf("listed %v", got)
	}
	release, err := filelock.LockShared(cargoTargetLock(dir))
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	runTidy(context.Background(), []tidyStep{{list: e.cacheItems}}, &log)
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("a target a job holds went: %q", log.String())
	}
	release()
	runTidy(context.Background(), []tidyStep{{list: e.cacheItems}}, &log)
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("once free, the target over its cap stayed: %q", log.String())
	}
	if _, err := os.Stat(under); err != nil {
		t.Fatalf("the target under its cap went: %q", log.String())
	}
}

func TestBuildScriptsRunAgainInANewImage(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	fp := filepath.Join(dir, cargoTarget, "debug", ".fingerprint", "ring-1234")
	_ = os.MkdirAll(fp, 0o755)
	_ = os.WriteFile(filepath.Join(fp, "lib-ring"), []byte("x"), 0o644)
	_, release := prepareCargoTarget(ctx, dir, "img1")
	release()
	// The same image again keeps every build script's result.
	_ = os.WriteFile(filepath.Join(fp, "run-build-script-build-script-build"), []byte("x"), 0o644)
	_, release = prepareCargoTarget(ctx, dir, "img1")
	release()
	if _, err := os.Stat(filepath.Join(fp, "run-build-script-build-script-build")); err != nil {
		t.Error("the same image ran build scripts again")
	}
	// Another image runs them again, in the same dir.
	_, release = prepareCargoTarget(ctx, dir, "img2")
	release()
	if _, err := os.Stat(filepath.Join(fp, "run-build-script-build-script-build")); !os.IsNotExist(err) {
		t.Error("a new image kept build-script results")
	}
	if _, err := os.Stat(filepath.Join(fp, "lib-ring")); err != nil {
		t.Error("a new image threw the compiled crates away")
	}
}

func TestBuildCachesFollowTheCacheDir(t *testing.T) {
	big := t.TempDir()
	t.Setenv("TAKT_CACHE_DIR", big)
	if got := buildCacheDir("app"); got != filepath.Join(big, "cache", "app") {
		t.Fatalf("build cache dir %q", got)
	}
	touchCache(big)
	if info, _ := os.Stat(big); time.Since(info.ModTime()) > time.Minute {
		t.Error("touchCache didn't mark it used")
	}
	if !inUse("/a/b", map[string]bool{"/a/b/c": true}) || inUse("/a/b", map[string]bool{"/a/bc": true}) {
		t.Error("inUse matches by path prefix only on whole components")
	}
}

// --- VM images --------------------------------------------------------------

func TestWindowsImageGoesWhenOldOrUnwanted(t *testing.T) {
	dir := t.TempDir()
	cur := filepath.Join(dir, "images", "cur")
	older := filepath.Join(dir, "images", "older")
	_ = os.MkdirAll(cur, 0o755)
	_ = os.MkdirAll(older, 0o755)
	day := 24 * time.Hour
	now := time.Now()
	e := &tidyEnv{now: now, root: t.TempDir()}
	img := func(format int, built time.Duration) *winImage {
		return &winImage{Format: format, BuiltAt: now.Add(-built), Dir: cur}
	}
	cases := []struct {
		name string
		w    winTidy
		want map[string]bool
	}{
		{"in use", winTidy{dir: dir, wanted: true, current: img(winImageFormat, 40*day)}, map[string]bool{"Windows image older": true}},
		{"busy", winTidy{dir: dir, wanted: false, busy: true, current: img(winImageFormat, 40*day)}, map[string]bool{}},
		{"old format", winTidy{dir: dir, wanted: true, current: img(winImageFormat-1, day)}, map[string]bool{"Windows image cur": true, "Windows image older": true}},
		{"off, recent", winTidy{dir: dir, wanted: false, current: img(winImageFormat, 3*day)}, map[string]bool{"Windows image cur": false, "Windows image older": true}},
		{"off, a month", winTidy{dir: dir, wanted: false, current: img(winImageFormat, 40*day)}, map[string]bool{"Windows image cur": true, "Windows image older": true}},
	}
	for _, c := range cases {
		got := names(windowsImageItems(e, c.w))
		if len(got) != len(c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
			continue
		}
		for k, v := range c.want {
			if e, ok := got[k]; !ok || e != v {
				t.Errorf("%s: %s listed %v expired %v, want %v", c.name, k, ok, e, v)
			}
		}
	}
	// A job's use counts, not only the build.
	markUsed(filepath.Join(dir, "last-used"))
	got := names(windowsImageItems(e, winTidy{dir: dir, wanted: false, current: img(winImageFormat, 40*day)}))
	if got["Windows image cur"] {
		t.Error("an image a job used today counts as unused")
	}
}

func TestTartImagesTheSettingsNeedStay(t *testing.T) {
	home := t.TempDir()
	t.Setenv("TART_HOME", home)
	now := time.Now()
	day := 24 * time.Hour
	mk := func(ref string, age time.Duration) tartEntry {
		p := tartRefPath(home, ref)
		_ = os.MkdirAll(p, 0o755)
		at := now.Add(-age)
		_ = os.Chtimes(p, at, at)
		return tartEntry{Name: ref, Path: p}
	}
	base := "ghcr.io/cirruslabs/macos-tahoe-base"
	live := mk(base+"@sha256:live", 90*day)
	oldDigest := mk(base+"@sha256:old", 60*day)
	_ = os.Symlink(live.Path, tartRefPath(home, base+":latest"))
	tag := tartEntry{Name: base + ":latest", Path: tartRefPath(home, base+":latest")}
	retired := mk("ghcr.io/cirruslabs/macos-sequoia-xcode@sha256:x", 40*day)
	recentOld := mk("ghcr.io/cirruslabs/macos-sequoia-base@sha256:y", 5*day)
	used := mk("ghcr.io/cirruslabs/macos-sequoia-base@sha256:z", 50*day)
	root := t.TempDir()
	markUsed(tartUseMarker(root, used.Name)) // a job used it today
	e := &tidyEnv{now: now, root: root}
	got := names(tartImageItems(e, []tartEntry{live, oldDigest, tag, retired, recentOld, used}, []string{base + ":latest"}))
	want := map[string]bool{"Tart image " + oldDigest.Name: true, "Tart image " + retired.Name: true, "Tart image " + recentOld.Name: false}
	if len(got) != len(want) {
		t.Fatalf("listed %v, want %v", got, want)
	}
	for k, v := range want {
		if e, ok := got[k]; !ok || e != v {
			t.Errorf("%s: listed %v expired %v, want %v", k, ok, e, v)
		}
	}
}

// --- The Mac's Linux VM -------------------------------------------------------

func TestTidyInLinuxVMReadsWhatTheVMFreed(t *testing.T) {
	old := linuxVMTidy
	defer func() { linuxVMTidy = old }()
	linuxVMTidy = func(context.Context) (string, error) {
		return "some log line\n{\"freed\":{\"images\":6442450944}}\n", nil
	}
	var log bytes.Buffer
	rep := tidyInLinuxVM(context.Background(), &log)
	if rep.Freed[tidyImages] != 6*gb || !strings.Contains(log.String(), "in the Linux VM") {
		t.Fatalf("report %v, log %q", rep, log.String())
	}
	linuxVMTidy = func(context.Context) (string, error) { return "", errVMNotRunning }
	log.Reset()
	if rep := tidyInLinuxVM(context.Background(), &log); rep.total() != 0 || log.Len() != 0 {
		t.Errorf("a stopped VM: report %v, log %q", rep, log.String())
	}
	linuxVMTidy = func(context.Context) (string, error) { return "", errors.New("exit status 2") }
	log.Reset()
	if rep := tidyInLinuxVM(context.Background(), &log); rep.total() != 0 || !strings.Contains(log.String(), "couldn't tidy") {
		t.Errorf("a failing VM: report %v, log %q", rep, log.String())
	}
}

func TestTaktDockerBytesCountsOnlyWhatThePolicyCanFree(t *testing.T) {
	df := `{"Images":[
	  {"Repository":"takt/app","Tag":"new","UniqueSize":"8GB","CreatedAt":"2026-11-30 22:00:00 +0100 CET"},
	  {"Repository":"takt/app","Tag":"old","UniqueSize":"1GB","CreatedAt":"2026-11-20 22:00:00 +0100 CET"},
	  {"Repository":"takt-user","Tag":"b","UniqueSize":"2GB","CreatedAt":"2026-11-30 22:00:00 +0100 CET"},
	  {"Repository":"postgres","Tag":"16","UniqueSize":"5GB","CreatedAt":"2026-11-30 22:00:00 +0100 CET"}],
	 "Volumes":[{"Name":"takt-app-cache","Labels":"","Size":"3GB"},{"Name":"mydata","Labels":"","Size":"9GB"}],
	 "BuildCache":[{"Size":"7GB"}]}`
	got := taktDockerBytes(df)
	// Takt's images (the newest too, which goes under pressure) and the job
	// user's image: not postgres, not volumes that aren't Takt's, not the
	// shared build cache.
	want := uint64(parseDockerSize("8GB")+parseDockerSize("1GB")+parseDockerSize("2GB")) << 20
	if got != want {
		t.Fatalf("got %d want %d", got, want)
	}
}

func TestJobsAtOnceEachGetACargoTargetOfTheirOwn(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cache", "app")
	_ = os.MkdirAll(dir, 0o755)
	ctx := context.Background()
	first, releaseFirst := prepareCargoTarget(ctx, dir, "img")
	second, releaseSecond := prepareCargoTarget(ctx, dir, "img")
	if first != cargoTarget || second != cargoTarget+".2" {
		t.Fatalf("two jobs at once got %q and %q", first, second)
	}
	// The first job ends: the next one takes its warm target, not a third.
	releaseFirst()
	third, releaseThird := prepareCargoTarget(ctx, dir, "img")
	if third != cargoTarget {
		t.Fatalf("the freed target wasn't reused: %q", third)
	}
	releaseSecond()
	releaseThird()
	if ok, spare := isCargoTarget(second); !ok || !spare {
		t.Fatalf("%q isn't seen as a spare target", second)
	}
	if ok, _ := isCargoTarget("cargo-target-aaaaaaaaaaaa"); ok {
		t.Fatal("a per-image target from before counts as a target")
	}
}

func TestMoreJobsThanCargoTargetsShareTheFirst(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cache", "app")
	_ = os.MkdirAll(dir, 0o755)
	for n := 1; n <= cargoTargetsMax; n++ {
		name, release := prepareCargoTarget(context.Background(), dir, "img")
		defer release()
		if name != cargoTargetName(n) {
			t.Fatalf("job %d got %q", n, name)
		}
	}
	name, release := prepareCargoTarget(context.Background(), dir, "img")
	defer release()
	if name != cargoTarget {
		t.Fatalf("the job past the last target got %q", name)
	}
}

func TestASpareCargoTargetGoesAfterADayUnused(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "cache", "app")
	for _, n := range []string{cargoTarget, cargoTarget + ".2", cargoTarget + ".3"} {
		_ = os.MkdirAll(filepath.Join(dir, n, "debug"), 0o755)
	}
	old := time.Now().Add(-2 * cargoSpareMaxAge)
	_ = os.Chtimes(filepath.Join(dir, cargoTarget), old, old)
	_ = os.Chtimes(filepath.Join(dir, cargoTarget+".2"), old, old)
	e := &tidyEnv{now: time.Now(), root: root, cacheDisk: fakeDisk(90*gb, 100*gb, 0)}
	runTidy(context.Background(), e.steps(), &bytes.Buffer{})
	if _, err := os.Stat(filepath.Join(dir, cargoTarget+".2")); !os.IsNotExist(err) {
		t.Error("a spare target unused for two days stayed")
	}
	for _, n := range []string{cargoTarget, cargoTarget + ".3"} {
		if _, err := os.Stat(filepath.Join(dir, n)); err != nil {
			t.Errorf("%s went: %v", n, err)
		}
	}
}
