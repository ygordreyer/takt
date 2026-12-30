package coord

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/sched"
)

func TestAPauseOutlastsARestartAndResumeEndsIt(t *testing.T) {
	dir := t.TempDir()
	c, err := New(Config{StateDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	_ = c.store.UpsertMachine(model.Machine{Name: "gpubox", Online: true, Cores: 12})
	_ = c.store.UpsertMachine(model.Machine{Name: "workstation", Coordinator: true, Online: true, Cores: 24})
	m, err := stopUsing(c, "gpubox", true)
	if err != nil || !m.Paused() {
		t.Fatalf("pause: %+v %v", m, err)
	}
	since := m.PausedSince
	if again, _ := stopUsing(c, "gpubox", true); !again.PausedSince.Equal(since) {
		t.Fatalf("pausing again moved its start from %v to %v", since, again.PausedSince)
	}
	// The coordinator's own machine pauses like any other.
	if own, err := stopUsing(c, "workstation", true); err != nil || !own.Paused() || !own.Coordinator {
		t.Fatalf("pause the coordinator's machine: %+v %v", own, err)
	}
	// A fresh probe of gpubox keeps the pause: only pause and resume change it.
	probed := model.Machine{Name: "gpubox", Online: true, Cores: 12}
	cur, _, _ := c.store.GetMachine("gpubox")
	keepCoordinatorFields(&probed, cur)
	if !probed.Paused() {
		t.Fatal("a probe dropped the pause")
	}
	if _, err := stopUsing(c, "nope", true); err == nil {
		t.Fatal("paused a machine that doesn't exist")
	}
	c.Close()

	c2, err := New(Config{StateDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	for _, name := range []string{"gpubox", "workstation"} {
		if m, _, _ := c2.store.GetMachine(name); !m.Paused() {
			t.Fatalf("%s isn't paused after a restart", name)
		}
	}
	st, _ := c2.Status()
	for _, m := range st.Machines {
		if m.Name == "gpubox" && m.State != model.StateMachineStopped {
			t.Fatalf("status calls paused gpubox %q", m.State)
		}
	}
	if m, err := stopUsing(c2, "gpubox", false); err != nil || m.Paused() {
		t.Fatalf("resume: %+v %v", m, err)
	}
}

// With jobs off and auto-sleep on, a machine nobody has used for a while
// goes to sleep; one somebody is using stays awake.
func TestAPausedMachineSleepsOnceNobodyUsesIt(t *testing.T) {
	c, slept, _ := powerCoord(t)
	now := time.Now()
	busy, idle := 60, int((AutoSleepAfter + time.Minute).Seconds())
	mac := model.Machine{Name: "mac", OS: "darwin", Online: true, Cores: 10, MemTotalMB: 16000, MemAvailMB: 12000,
		Features: []string{"darwin"}, Power: ready(), AutoSleep: true, PausedSince: now.Add(-time.Hour), InputIdleSec: &busy}
	c.mu.Lock()
	c.powerTickLocked([]model.Machine{mac}, nil, nil, nil, now)
	c.lastBusy["mac"] = now.Add(-AutoSleepAfter - time.Minute)
	c.powerTickLocked([]model.Machine{mac}, nil, nil, nil, now)
	c.mu.Unlock()
	if n := got(slept); n != "" {
		t.Fatalf("%s went to sleep while someone used it", n)
	}
	mac.InputIdleSec = &idle
	c.mu.Lock()
	c.powerTickLocked([]model.Machine{mac}, nil, nil, nil, now)
	c.mu.Unlock()
	if n := got(slept); n != "mac" {
		t.Fatalf("slept %q, want mac", n)
	}
}

func TestAPausedMachineIsNeitherSleptNorWoken(t *testing.T) {
	c, slept, woke := powerCoord(t)
	now := time.Now()
	gpubox := model.Machine{Name: "gpubox", OS: "linux", Online: true, Cores: 12, MemTotalMB: 31000, MemAvailMB: 28000,
		Features: []string{"linux"}, Power: ready(), AutoSleep: true, PausedSince: now.Add(-time.Hour)}
	c.mu.Lock()
	c.powerTickLocked([]model.Machine{gpubox}, nil, nil, nil, now)
	c.lastBusy["gpubox"] = now.Add(-AutoSleepAfter - time.Minute)
	c.powerTickLocked([]model.Machine{gpubox}, nil, nil, nil, now)
	c.mu.Unlock()
	if n := got(slept); n != "" {
		t.Fatalf("paused %s went to sleep", n)
	}
	// Asleep (paused after Takt put it to sleep), and a job only it runs is queued.
	gpubox.Online, gpubox.AsleepSince = false, now
	job := model.Job{ID: "j", Needs: model.Needs{Cores: 2, MemMB: 2048, Features: []string{"linux"}}}
	c.mu.Lock()
	c.powerTickLocked([]model.Machine{gpubox}, nil, []model.Job{job}, nil, now)
	c.mu.Unlock()
	if n := got(woke); n != "" {
		t.Fatalf("paused %s was woken for work", n)
	}
}

func TestADrainingMachineIsNotPutToSleep(t *testing.T) {
	c, slept, _ := powerCoord(t)
	now := time.Now()
	gpubox := model.Machine{Name: "gpubox", OS: "linux", Online: true, Cores: 12, MemTotalMB: 31000, MemAvailMB: 28000,
		Features: []string{"linux"}, Power: ready(), AutoSleep: true, DrainingSince: now.Add(-time.Hour), RemoveWhenDrained: true}
	c.mu.Lock()
	c.powerTickLocked([]model.Machine{gpubox}, nil, nil, nil, now)
	c.lastBusy["gpubox"] = now.Add(-AutoSleepAfter - time.Minute)
	c.powerTickLocked([]model.Machine{gpubox}, nil, nil, nil, now)
	c.mu.Unlock()
	if n := got(slept); n != "" {
		t.Fatalf("draining %s went to sleep", n)
	}
}

func TestASleepAnsweredLateKeepsARemovalAndADrain(t *testing.T) {
	c, _, _ := powerCoord(t)
	_ = c.store.UpsertMachine(model.Machine{Name: "gpubox", Online: true, Cores: 12})
	if err := c.setAsleepSince("gpubox", time.Now()); err != nil {
		t.Fatal(err)
	}
	// Drained while its worker was asked to sleep, which then failed.
	if _, err := c.DrainMachine("gpubox", true, false); err != nil {
		t.Fatal(err)
	}
	_ = c.setAsleepSince("gpubox", time.Time{})
	if m, _, _ := c.store.GetMachine("gpubox"); !m.Draining() || m.Asleep() {
		t.Fatalf("the failed sleep undid the drain: %+v", m)
	}
	// Removed while it was asked to sleep.
	_ = c.store.DeleteMachine("gpubox")
	if err := c.setAsleepSince("gpubox", time.Time{}); err == nil {
		t.Fatal("wrote a removed machine")
	}
	if _, ok, _ := c.store.GetMachine("gpubox"); ok {
		t.Fatal("the failed sleep put a removed machine back")
	}
}

func TestAMachinePausesOnlyItselfOverHTTPS(t *testing.T) {
	c, cfg := remoteFleet(t)
	_ = c.store.UpsertMachine(model.Machine{Name: "gpubox", Online: true, Cores: 12})
	_ = c.store.UpsertMachine(model.Machine{Name: "workstation", Coordinator: true, Online: true, Cores: 24})
	cl := NewRemoteClient(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// No machine named: the token's own, gpubox.
	res, err := cl.SetPaused(ctx, "", true)
	if err != nil || res.Machine.Name != "gpubox" || !res.Machine.Paused() {
		t.Fatalf("gpubox pausing itself: %+v %v", res, err)
	}
	if res, err := cl.SetPaused(ctx, "gpubox", false); err != nil || res.Machine.Paused() {
		t.Fatalf("gpubox resuming itself by name: %+v %v", res, err)
	}
	// Any joined machine changes another's settings, unless it isn't trusted.
	if err := c.SetSubmit("gpubox", false, "a test"); err != nil {
		t.Fatal(err)
	}
	// Another machine: refused, and left alone.
	_, err = cl.SetPaused(ctx, "workstation", true)
	if err == nil || !strings.Contains(err.Error(), "only its own") {
		t.Fatalf("gpubox pausing the coordinator's machine: %v", err)
	}
	if m, _, _ := c.store.GetMachine("workstation"); m.Paused() {
		t.Fatal("gpubox paused the coordinator's machine")
	}
	ms, err := cl.Machines(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range ms {
		if m.State == "" {
			t.Fatalf("machines lists %s without its state", m.Name)
		}
	}

	// The coordinator's own socket pauses any machine, and needs a name.
	srv := httptest.NewServer(c.routes())
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/pause", "application/json", strings.NewReader(`{"machine":"gpubox"}`))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("socket pause of gpubox: %v %v", resp, err)
	}
	resp.Body.Close()
	if m, _, _ := c.store.GetMachine("gpubox"); !m.Paused() {
		t.Fatal("the socket's pause didn't stick")
	}
	resp, err = http.Post(srv.URL+"/resume", "application/json", strings.NewReader(`{}`))
	if err != nil || resp.StatusCode != 400 {
		t.Fatalf("socket resume with no machine: %v %v", resp, err)
	}
	resp.Body.Close()
}

func TestTheDashboardPausesFromThisMachineOnly(t *testing.T) {
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.store.UpsertMachine(model.Machine{Name: "gpubox", Online: true, Cores: 12})
	srv := httptest.NewServer(c.WebHandler())
	defer srv.Close()
	post := func(path string, header bool) int {
		req, _ := http.NewRequest("POST", srv.URL+path, strings.NewReader(`{"machine":"gpubox"}`))
		if header {
			req.Header.Set("X-Takt", "1")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := post("/api/pause", false); code != http.StatusForbidden {
		t.Fatalf("pause without the X-Takt header: %d", code)
	}
	if code := post("/api/pause", true); code != 200 {
		t.Fatalf("pause: %d", code)
	}
	if m, _, _ := c.store.GetMachine("gpubox"); !m.Paused() {
		t.Fatal("the dashboard's pause didn't stick")
	}
	if code := post("/api/resume", true); code != 200 {
		t.Fatalf("resume: %d", code)
	}
	if m, _, _ := c.store.GetMachine("gpubox"); m.Paused() {
		t.Fatal("the dashboard's resume didn't stick")
	}
}

func TestAJobThatFitsOnlyStoppedMachinesSaysSo(t *testing.T) {
	now := time.Now()
	ms := []model.MachineStatus{
		{Machine: model.Machine{Name: "workstation", Hostname: "workstation", Coordinator: true, OS: "linux", Cores: 24, MemTotalMB: 61440, MemAvailMB: 50000, Online: true, Features: []string{"linux"}}},
		{Machine: model.Machine{Name: "build-mac", OS: "darwin", Cores: 10, MemTotalMB: 16384, MemAvailMB: 12000, Online: true,
			Features: []string{"darwin", "macos-vm"}, PausedSince: now.Add(-time.Hour)}},
	}
	usage := map[string]sched.Usage{}
	mac := model.Job{ID: "ios", Needs: model.Needs{Cores: 2, MemMB: 4096, Features: []string{"darwin"}}}
	if got := explainWaitReason(mac, ms, usage, "", nil, false, now); got != "waits for build-mac to run jobs again (its Run jobs here is off; takt machine set build-mac --jobs on turns it on)" {
		t.Fatalf("wait reason %q", got)
	}
	// Every machine stopped, no feature asked.
	ms[0].PausedSince = now
	plain := model.Job{ID: "any", Needs: model.Needs{Cores: 1, MemMB: 512}}
	if got := explainWaitReason(plain, ms, usage, "", nil, false, now); got != "waits for workstation or build-mac to run jobs again (their Run jobs here is off; takt machine set <machine> --jobs on turns it on)" {
		t.Fatalf("wait reason %q", got)
	}
	// A --here job only the coordinator's machine runs names it by its hostname.
	here := model.Job{ID: "here", Here: true, Needs: model.Needs{Cores: 1, MemMB: 512, Features: []string{"on:workstation"}}}
	if got := explainWaitReason(here, ms, usage, "", nil, false, now); got != "waits for workstation to run jobs again (its Run jobs here is off; takt machine set workstation --jobs on turns it on)" {
		t.Fatalf("wait reason %q", got)
	}
	// With one machine free, what holds it says more; the stopped one comes last.
	ms[0].PausedSince = time.Time{}
	usage["workstation"] = sched.Usage{Cores: 48}
	ms[0].CPUUsePct = 99
	got := explainWaitReason(plain, ms, usage, "", nil, false, now)
	if !strings.HasPrefix(got, "workstation: ") || !strings.Contains(got, "build-mac: jobs off since") {
		t.Fatalf("wait reason %q", got)
	}
}

func TestAutoSleepFromTheDashboardAndFromTheMachineItself(t *testing.T) {
	c, cfg := remoteFleet(t)
	_ = c.store.UpsertMachine(model.Machine{Name: "gpubox", Online: true, Cores: 12, Power: ready()})
	_ = c.store.UpsertMachine(model.Machine{Name: "homeserver", Online: true, Cores: 4, Power: ready()})
	_ = c.store.UpsertMachine(model.Machine{Name: "build-mac", Online: true, Cores: 10})

	// The dashboard, with its header, calls what takt machine set does.
	srv := httptest.NewServer(c.WebHandler())
	defer srv.Close()
	req, _ := http.NewRequest("POST", srv.URL+"/api/auto-sleep", strings.NewReader(`{"machine":"homeserver","on":true}`))
	req.Header.Set("X-Takt", "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("dashboard auto-sleep: %v %v", resp, err)
	}
	resp.Body.Close()
	if m, _, _ := c.store.GetMachine("homeserver"); !m.AutoSleep {
		t.Fatal("the dashboard's auto-sleep didn't stick")
	}
	// Status says which machines can't sleep, and why; never the coordinator's.
	st, _ := c.Status()
	why := map[string]string{}
	for _, m := range st.Machines {
		why[m.Name] = m.SleepWhyNot
	}
	if why["homeserver"] != "" || why["workstation"] != "" || why["build-mac"] == "" {
		t.Fatalf("sleep_why_not: %q", why)
	}

	// Over HTTPS gpubox sets its own auto-sleep.
	cl := NewRemoteClient(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := cl.SetAutoSleep(ctx, "gpubox", true); err != nil {
		t.Fatalf("gpubox turning on its own auto-sleep: %v", err)
	}
	if m, _, _ := c.store.GetMachine("gpubox"); !m.AutoSleep {
		t.Fatal("gpubox's own auto-sleep didn't stick")
	}
	// Any joined machine changes another's settings, unless it isn't trusted.
	if err := c.SetSubmit("gpubox", false, "a test"); err != nil {
		t.Fatal(err)
	}
	if err := cl.SetAutoSleep(ctx, "homeserver", false); err == nil || !strings.Contains(err.Error(), "only its own") {
		t.Fatalf("gpubox turning off homeserver's auto-sleep: %v", err)
	}
	if m, _, _ := c.store.GetMachine("homeserver"); !m.AutoSleep {
		t.Fatal("gpubox changed homeserver's auto-sleep")
	}
}

func TestADrainLetsRunningJobsFinishAndSendsTheMachineNoNewOne(t *testing.T) {
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.store.UpsertMachine(model.Machine{Name: "gpubox", OS: "linux", Online: true, Cores: 12, MemTotalMB: 31000, MemAvailMB: 28000, Features: []string{"linux"}})
	_ = c.store.SaveJob(model.Job{ID: "long", State: model.StateRunning, Machine: "gpubox", Detached: true, Needs: model.Needs{Cores: 2, MemMB: 1024}, StartedAt: time.Now()})

	res, err := c.DrainMachine("gpubox", true, false)
	if err != nil || !res.Machine.Draining() || res.Running != 1 {
		t.Fatalf("drain: %+v %v", res, err)
	}
	since := res.Machine.DrainingSince
	if again, _ := c.DrainMachine("gpubox", true, false); !again.Machine.DrainingSince.Equal(since) {
		t.Fatalf("draining again moved its start from %v to %v", since, again.Machine.DrainingSince)
	}
	// Its running job runs on; a new one goes elsewhere or waits.
	c.scheduleTick()
	if j, _, _ := c.store.GetJob("long"); j.State != model.StateRunning {
		t.Fatalf("the drain stopped its running job: %s", j.State)
	}
	m, _, _ := c.store.GetMachine("gpubox")
	job := model.Job{ID: "new", Needs: model.Needs{Cores: 1, MemMB: 512, Features: []string{"linux"}}}
	if sched.MachineFitsStatic(m, job, job.Needs, time.Now()) {
		t.Fatal("a draining machine took a new job")
	}
	if m.MachineState() != model.StateDraining {
		t.Fatalf("state %q", m.MachineState())
	}
	// A probe keeps the drain: only drain and Run jobs here change it.
	probed := model.Machine{Name: "gpubox", Online: true, Cores: 12}
	keepCoordinatorFields(&probed, m)
	if !probed.Draining() {
		t.Fatal("a probe dropped the drain")
	}
	if res, err := c.DrainMachine("gpubox", false, false); err != nil || res.Machine.Draining() {
		t.Fatalf("cancel: %+v %v", res, err)
	}
	// Run jobs here on ends a drain too, as the dashboard's ⋯ menu does.
	_, _ = c.DrainMachine("gpubox", true, true)
	if m, err := stopUsing(c, "gpubox", false); err != nil || m.Draining() || m.RemoveWhenDrained {
		t.Fatalf("jobs on: %+v %v", m, err)
	}
}

func TestADrainWithRemoveRemovesTheMachineOnceItsJobsEnd(t *testing.T) {
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.store.UpsertMachine(model.Machine{Name: "gpubox", OS: "linux", Online: true, Cores: 12})
	_ = c.store.UpsertMachine(model.Machine{Name: "workstation", Coordinator: true, OS: "linux", Online: true, Cores: 24})
	_ = c.store.SaveJob(model.Job{ID: "long", State: model.StateRunning, Machine: "gpubox", Detached: true, Needs: model.Needs{Cores: 2, MemMB: 1024}, StartedAt: time.Now()})

	if _, err := c.DrainMachine("workstation", true, true); err == nil || !strings.Contains(err.Error(), "leaves with the fleet") {
		t.Fatalf("drain --remove of the coordinator's machine: %v", err)
	}
	if res, err := c.DrainMachine("gpubox", true, true); err != nil || !res.Machine.RemoveWhenDrained || res.Running != 1 {
		t.Fatalf("drain --remove: %+v %v", res, err)
	}
	// Draining again without --remove doesn't forget it.
	if res, _ := c.DrainMachine("gpubox", true, false); !res.Machine.RemoveWhenDrained {
		t.Fatal("a second drain forgot --remove")
	}
	c.scheduleTick()
	if _, ok, _ := c.store.GetMachine("gpubox"); !ok {
		t.Fatal("removed while a job still ran there")
	}
	j, _, _ := c.store.GetJob("long")
	j.State = model.StateDone
	_ = c.store.SaveJob(j)
	c.scheduleTick()
	if _, ok, _ := c.store.GetMachine("gpubox"); ok {
		t.Fatal("still in the fleet after its last job ended")
	}
}

func TestAMachineDrainsOnlyItselfOverHTTPS(t *testing.T) {
	c, cfg := remoteFleet(t)
	_ = c.store.UpsertMachine(model.Machine{Name: "gpubox", Online: true, Cores: 12})
	_ = c.store.UpsertMachine(model.Machine{Name: "workstation", Coordinator: true, Online: true, Cores: 24})
	cl := NewRemoteClient(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if res, err := cl.DrainMachine(ctx, "gpubox", true, false); err != nil || !res.Machine.Draining() {
		t.Fatalf("gpubox draining itself: %+v %v", res, err)
	}
	if res, err := cl.DrainMachine(ctx, "gpubox", false, false); err != nil || res.Machine.Draining() {
		t.Fatalf("gpubox ending its drain: %+v %v", res, err)
	}
	// Any joined machine changes another's settings, unless it isn't trusted.
	if err := c.SetSubmit("gpubox", false, "a test"); err != nil {
		t.Fatal(err)
	}
	if _, err := cl.DrainMachine(ctx, "workstation", true, false); err == nil || !strings.Contains(err.Error(), "only its own") {
		t.Fatalf("gpubox draining the coordinator's machine: %v", err)
	}
	if m, _, _ := c.store.GetMachine("workstation"); m.Draining() {
		t.Fatal("gpubox drained the coordinator's machine")
	}
}

// A probe asked before a machine was removed answers after: it must not
// bring the machine back. One asked before a drain must not undo it.
func TestAProbeAnsweredLateKeepsARemovalAndADrain(t *testing.T) {
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	gpubox := model.Machine{Name: "gpubox", OS: "linux", Online: true, Cores: 12}
	_ = c.store.UpsertMachine(gpubox)
	asked, answer := make(chan struct{}), make(chan struct{})
	c.probeFn = func(ctx context.Context, m model.Machine) (model.Machine, error) {
		asked <- struct{}{}
		<-answer
		return gpubox, nil
	}
	late := func(during func()) {
		t.Helper()
		done := make(chan error)
		go func() { done <- c.probeRemote(gpubox, false) }()
		<-asked
		during()
		close(answer)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		answer = make(chan struct{})
	}

	late(func() { _, _ = c.DrainMachine("gpubox", true, false) })
	if m, _, _ := c.store.GetMachine("gpubox"); !m.Draining() {
		t.Fatal("a probe asked before the drain undid it")
	}
	late(func() {
		if err := c.RemoveMachine("gpubox"); err != nil {
			t.Fatal(err)
		}
	})
	if _, ok, _ := c.store.GetMachine("gpubox"); ok {
		t.Fatal("a probe asked before takt remove brought the machine back")
	}
	// One started from an older list of machines, after the removal.
	go func() { <-asked; close(answer) }()
	if err := c.probeRemote(gpubox, false); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := c.store.GetMachine("gpubox"); ok {
		t.Fatal("a probe started after takt remove brought the machine back")
	}
}

func TestAJobThatFitsOnlyADrainingMachineSaysSo(t *testing.T) {
	now := time.Now()
	ms := []model.MachineStatus{
		{Machine: model.Machine{Name: "build-mac", OS: "darwin", Cores: 10, MemTotalMB: 16384, MemAvailMB: 12000, Online: true,
			Features: []string{"darwin"}, DrainingSince: now.Add(-time.Hour)}},
	}
	mac := model.Job{ID: "ios", Needs: model.Needs{Cores: 2, MemMB: 4096, Features: []string{"darwin"}}}
	want := "needs darwin; waits for build-mac: draining since " + sched.SinceClock(ms[0].DrainingSince, now) + "; it takes no new job while the ones running there finish"
	if got := explainWaitReason(mac, ms, map[string]sched.Usage{}, "", nil, false, now); got != want {
		t.Fatalf("wait reason %q", got)
	}
	if got := awaySentence("build-mac", sched.Refuse(ms[0].Machine, sched.Usage{}, mac, mac.Needs, now)); got != "Waits for build-mac, which is draining" {
		t.Fatalf("short %q", got)
	}
}

// End to end: a machine drained with --remove finishes the job it runs
// there, takes no new one, and leaves the fleet once that job is done.
func TestADrainedMachineFinishesItsJobThenLeaves(t *testing.T) {
	hostJobs(t)
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.probeFn = idleProbe
	serveLink(t, c)
	_, tok, err := c.joinLine(JoinOptions{})
	if err != nil {
		t.Fatal(err)
	}
	joinWith(t, c, "spare", tok)
	c.StartLoops()

	running, err := c.Submit(model.Job{Command: "sleep 2; echo finished", Kind: "long", Detached: true, Needs: model.Needs{Cores: 1, MemMB: 256}})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the job to start on spare", 30*time.Second, func() bool {
		j, _, _ := c.store.GetJob(running.ID)
		return j.State == model.StateRunning && j.Machine == "spare"
	})
	if res, err := c.DrainMachine("spare", true, true); err != nil || res.Running != 1 {
		t.Fatalf("drain --remove: %+v %v", res, err)
	}
	next, err := c.Submit(model.Job{Command: "echo next", Kind: "next", Detached: true, Needs: model.Needs{Cores: 1, MemMB: 256}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if done, err := c.Wait(ctx, running.ID); err != nil || done.State != model.StateDone {
		t.Fatalf("the running job didn't finish: %+v %v", done, err)
	}
	waitFor(t, "spare to leave the fleet", 30*time.Second, func() bool {
		_, ok, _ := c.store.GetMachine("spare")
		return !ok
	})
	if j, _, _ := c.store.GetJob(next.ID); j.State != model.StateQueued {
		t.Fatalf("a job submitted after the drain ran: %+v", j)
	}
}

func TestDrainSurvivesStaleWritesAndFailedRevocation(t *testing.T) {
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	m := model.Machine{Name: "test", AutoSleep: true, Online: true}
	if err := c.store.UpsertMachine(m); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DrainMachine(m.Name, true, true); err != nil {
		t.Fatal(err)
	}
	if err := c.store.UpdateMachine(m); err != nil {
		t.Fatal(err)
	}
	if err := c.beginSleep(m.Name, true); err == nil {
		t.Fatal("automatic sleep raced drain")
	}
	if err := os.WriteFile(c.tokens.path, []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	c.scheduleTick()
	if cur, ok, err := c.store.GetMachine(m.Name); err != nil || !ok || !cur.Draining() || !cur.RemoveWhenDrained {
		t.Fatalf("lost drain on failed revocation: %+v %v", cur, err)
	}
	if err := os.WriteFile(c.tokens.path, []byte("[]"), 0600); err != nil {
		t.Fatal(err)
	}
	c.scheduleTick()
	if err := c.store.UpdateMachine(m); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := c.store.GetMachine(m.Name); ok {
		t.Fatal("stale update resurrected retired machine")
	}
}

func TestRetirementRetriesWhenTokenWriteFails(t *testing.T) {
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	token, err := c.tokens.mint()
	if err != nil {
		t.Fatal(err)
	}
	hello := link.Hello{Machine: "burst"}
	if _, err := c.tokens.auth(token, hello); err != nil {
		t.Fatal(err)
	}
	if err := c.store.UpsertMachine(model.Machine{Name: hello.Machine}); err != nil {
		t.Fatal(err)
	}
	// Fail the atomic token write while keeping both stores readable.
	block := c.tokens.path + ".tmp"
	if err := os.Mkdir(block, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DrainMachine(hello.Machine, true, true); err != nil {
		t.Fatal(err)
	}
	c.scheduleTick()
	if m, ok, err := c.store.GetMachine(hello.Machine); err != nil || !ok || !m.Draining() || !m.RemoveWhenDrained {
		t.Fatalf("retirement lost while token still valid: %+v %v", m, err)
	}
	if err := os.Remove(block); err != nil {
		t.Fatal(err)
	}
	c.scheduleTick()
	if _, ok, err := c.store.GetMachine(hello.Machine); err != nil || ok {
		t.Fatalf("retirement did not finish: %v", err)
	}
	if _, err := c.tokens.auth(token, hello); err != link.ErrRevoked {
		t.Fatalf("retired worker could rejoin: %v", err)
	}
}

// A wait nothing ends by itself is marked, so a takt run no one watches
// hands it back instead of waiting out its timeout. A full machine isn't one.
func TestAWaitOnlyAPersonEndsIsMarked(t *testing.T) {
	now := time.Now()
	ms := []model.MachineStatus{
		{Machine: model.Machine{Name: "laptop", OS: "linux", Cores: 8, MemTotalMB: 16384, MemAvailMB: 12000, Online: true, Features: []string{"linux", "on:laptop"}}},
		{Machine: model.Machine{Name: "server", OS: "linux", Cores: 8, MemTotalMB: 16384, MemAvailMB: 12000, Online: true, Features: []string{"linux"}}},
	}
	here := model.Job{ID: "here", Here: true, Needs: model.Needs{Cores: 1, MemMB: 512, Features: []string{"on:laptop"}}}
	full := map[string]sched.Usage{"laptop": {Cores: 8, Jobs: 4}, "server": {Cores: 8, Jobs: 4}}
	if w := waitWordsFor(here, ms, full, "", nil, false, now); w.person {
		t.Fatalf("a full machine frees up by itself: %q", w.why)
	}
	ms[0].PausedSince = now
	if w := waitWordsFor(here, ms, nil, "", nil, false, now); !w.person {
		t.Fatalf("Run jobs here off needs a person: %q", w.why)
	}
	// Another machine has room for a job that goes anywhere.
	plain := model.Job{ID: "any", SnapshotRef: "refs/x", Needs: model.Needs{Cores: 1, MemMB: 512}}
	if w := waitWordsFor(plain, ms, full, "", nil, false, now); w.person {
		t.Fatalf("the server only lacks room: %q", w.why)
	}
	ms[1].Online = false
	if w := waitWordsFor(plain, ms, nil, "", nil, false, now); !w.person {
		t.Fatalf("jobs off on the only machine online: %q", w.why)
	}
}

func TestLateMachineWritesKeepJobsOffAndInteractiveSettings(t *testing.T) {
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	m := model.Machine{Name: "box", Cores: 12, MemTotalMB: 32000}
	if err := c.store.UpsertMachine(m); err != nil {
		t.Fatal(err)
	}
	if _, err := c.StopUsing(m.Name, true); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SetInteractive(m.Name, true, "test"); err != nil {
		t.Fatal(err)
	}
	cores, mem := 3, 8192
	if err := c.SetInteractiveKeep(m.Name, &cores, &mem, "test"); err != nil {
		t.Fatal(err)
	}
	for _, write := range []func(model.Machine) error{c.store.UpdateMachine, c.store.UpsertMachine} {
		m.Version += "x"
		if err := write(m); err != nil {
			t.Fatal(err)
		}
		got, _, err := c.store.GetMachine(m.Name)
		if err != nil || got.Version != m.Version || !got.Paused() || !got.InteractiveMode() || got.InteractiveKeepCores != cores || got.InteractiveKeepMemMB != mem {
			t.Errorf("after %q: paused=%v interactive=%v keep=%d/%d err=%v", got.Version, got.Paused(), got.InteractiveMode(), got.InteractiveKeepCores, got.InteractiveKeepMemMB, err)
		}
	}
	stale, _, _ := c.store.GetMachine(m.Name)
	if _, err := c.StopUsing(m.Name, false); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SetInteractive(m.Name, false, "test"); err != nil {
		t.Fatal(err)
	}
	if err := c.store.UpdateMachine(stale); err != nil {
		t.Fatal(err)
	}
	if cur, _, _ := c.store.GetMachine(m.Name); cur.Paused() || cur.InteractiveMode() {
		t.Fatal("stale write undid resume or Interactive off")
	}
}
