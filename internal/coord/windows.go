package coord

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"takt.now/takt/internal/joblog"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

// Windows jobs: each runs on a Takt worker of its own inside a fresh VM on
// a KVM host (worker/winephemeral.go), and the fleet's Windows image is
// built once and shared through the registry (worker/winkeep.go). This file
// is the coordinator's half: tokens good for one job, the build lease, the
// event log for failures, and running a job on its VM's worker.

// --- One-job tokens ---------------------------------------------------

// mintFor makes a token already bound to machine name, for one job's VM
// on host.
func (t *tokenStore) mintFor(name, job, host string) (string, error) {
	tok, err := t.mint()
	if err != nil {
		return "", err
	}
	h := hashToken(tok)
	t.mu.Lock()
	defer t.mu.Unlock()
	toks := t.load()
	for i := range toks {
		if toks[i].Hash == h {
			toks[i].Machine, toks[i].Job, toks[i].Host = name, job, host
		}
	}
	return tok, t.save(toks)
}

// oneJob says whether tok is a job VM's token: good for that VM's worker
// to link up and report events, and for nothing a joined machine's token
// does besides (the client API, the image registry).
func (t *tokenStore) oneJob(tok string) bool {
	h := hashToken(tok)
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, x := range t.load() {
		if x.Hash == h {
			return x.Job != ""
		}
	}
	return false
}

// ephemeralJob is the job a machine's one-job token is for, or "".
func (t *tokenStore) ephemeralJob(name string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, x := range t.load() {
		if x.Machine == name && x.Job != "" && !x.Revoked {
			return x.Job
		}
	}
	return ""
}

// vmHost is the machine that runs the job VM whose worker is name, or "".
func (t *tokenStore) vmHost(name string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, x := range t.load() {
		if x.Machine == name && x.Job != "" {
			return x.Host
		}
	}
	return ""
}

// jobVMs are the tokens of job VMs: each job attempt's VM this coordinator
// started and hasn't forgotten.
func (t *tokenStore) jobVMs() []joinToken {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []joinToken
	for _, x := range t.load() {
		if x.Job != "" && x.Machine != "" {
			out = append(out, x)
		}
	}
	return out
}

// vmToken is the token of the job VM whose worker is name.
func (t *tokenStore) vmToken(name string) (joinToken, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, x := range t.load() {
		if x.Machine == name && x.Job != "" && !x.Revoked {
			return x, true
		}
	}
	return joinToken{}, false
}

// markStarted records that the job runs on the worker of VM name.
func (t *tokenStore) markStarted(name string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	toks := t.load()
	for i := range toks {
		if toks[i].Machine == name && toks[i].Job != "" {
			toks[i].Started = true
		}
	}
	_ = t.save(toks)
}

// drop forgets every token of a machine (a job's VM, gone with its job).
func (t *tokenStore) drop(name string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	toks := t.load()
	out := toks[:0]
	for _, x := range toks {
		if x.Machine != name {
			out = append(out, x)
		}
	}
	_ = t.save(out)
}

// winVMMachine names the worker in a job's VM: "win-<id>-r<attempt>".
func winVMMachine(j model.Job) string {
	id := j.ID
	if i := strings.LastIndex(id, "-"); i >= 0 {
		id = id[i+1:]
	}
	return fmt.Sprintf("win-%s-r%d", strings.ToLower(id), j.Attempt())
}

// winVMAttempt is the job attempt a job VM's worker name is for.
func winVMAttempt(name string) (int, bool) {
	i := strings.LastIndex(name, "-r")
	if !strings.HasPrefix(name, "win-") || i < 0 {
		return 0, false
	}
	n, err := strconv.Atoi(name[i+2:])
	return n, err == nil && n >= 0
}

// --- Running a Windows job on its VM's worker -------------------------

// WinVMBootTimeout is how long a job's VM has to boot and dial in.
var WinVMBootTimeout = 6 * time.Minute

// windowsVMBinary is the Windows build the job's VM runs: the staged one
// for a canary job. ok is false when this coordinator has none, and the
// host's SSH runner takes the job instead.
func windowsVMBinary(canary bool) (string, bool) {
	if canary {
		p := filepath.Join(worker.CanaryStagingDir(), worker.WindowsBinary)
		_, err := os.Stat(p)
		return p, err == nil
	}
	p := filepath.Join(BinDir(), worker.WindowsBinary)
	if _, err := os.Stat(p); err == nil {
		return p, true
	}
	// A coordinator from a release fetches its release's.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if _, err := fetchReleaseBuild(ctx, worker.WindowsBinary); err != nil {
		return p, false
	}
	return p, true
}

// vmLinkURLs are where a VM on host reaches the coordinator: through
// QEMU's gateway when the host is this machine, else this machine's
// addresses.
func (c *Coordinator) vmLinkURLs(host model.Machine) []string {
	urls := c.linkURLs("")
	if host.Coordinator {
		c.mu.Lock()
		port := c.linkPort
		c.mu.Unlock()
		urls = append([]string{"https://" + net.JoinHostPort("10.0.2.2", port)}, urls...)
	}
	return urls
}

// runWindowsVMJob runs j on a worker of its own in a fresh VM on host. It
// reports false when it couldn't start that way and the caller should
// fall back to the host's SSH runner.
func (c *Coordinator) runWindowsVMJob(ctx context.Context, j model.Job, host model.Machine, req worker.ExecRequest, capMem int, logFile io.Writer, closeLog func() error) bool {
	binary, ok := windowsVMBinary(j.Canary != "")
	if !ok {
		return false
	}
	name := winVMMachine(j)
	token, err := c.tokens.mintFor(name, j.ID, host.Name)
	if err != nil {
		return false
	}
	spec := worker.WinVMStart{Machine: name, JobID: j.ID, Attempt: j.Attempt(), Cores: req.Cores, MemMB: req.MemMB,
		URLs: c.vmLinkURLs(host), Pin: c.linkPin, Token: token, Interactive: req.Interactive, Owner: c.id,
		Setup: j.WindowsSetup, Env: j.WindowsEnv, Project: j.Project, Host: machineLabelFor(host), SetupFresh: j.NoCache}
	start := time.Now()
	// However the attempt ends (done, failed, cancelled, retried, sent back
	// to the queue), its VM goes and its worker is forgotten. A coordinator
	// restart ends it too: the VM goes now, and its token stays for the next
	// coordinator, which sends the job back to the queue (reattachRunningJobs).
	cleanup := func() {
		if !c.isStopping() { // a coordinator stopping leaves both to the next (reattachWindowsVM)
			c.endWindowsVM(name, host.Name, j.ID, j.Attempt())
		}
	}
	// Building the project's Windows image, which the first job of a
	// project on a host waits for, isn't the job's time: its timeout
	// counts from when its VM starts.
	budget := worker.WinSetupBudget(spec)
	if budget > 0 {
		j = c.setSetupSec(j, budget.Seconds(), "Windows image")
	}
	if host.Coordinator {
		spec.BinaryPath = binary // its worker reads the build this coordinator serves
	}
	// The project's setup is its first process, and only the start's answer
	// tells of it.
	if spec.Setup != "" && !c.grantLaunch(&j, host, host.Name, true) {
		cleanup()
		return true
	}
	body, _ := json.Marshal(spec)
	var started worker.WinVMStarted
	err = c.hub.Call(ctx, host.Name, c.jobLabels(host, j.Labels).call("windows-vm", "start"), bytes.NewReader(body), logFile, &started)
	if err != nil && strings.Contains(err.Error(), "refused") {
		c.tokens.drop(name)
		if budget > 0 {
			c.setSetupSec(j, 0, "")
		}
		return false // a worker from before ephemeral VMs: its SSH runner takes the job
	}
	// The start itself was cut off: the host's worker went away mid-start.
	// A start that failed says so in its answer.
	linkLost := err != nil
	if err == nil && started.Err != "" {
		err = errors.New(started.Err)
	}
	if budget > 0 {
		j = c.setSetupSec(j, started.SetupSec, "")
	}
	if !linkLost && started.SetupFailed {
		cleanup()
		reason := err.Error()
		if !started.SetupCached {
			_, _ = c.addEvent(host.Name, WorkerEvent{Kind: "windows-setup", Text: fmt.Sprintf(
				"%s on %s; its Windows jobs fail until takt.yml's windows or the Windows image changes (the log is job %s's)", reason, machineLabelFor(host), j.ID)})
		}
		c.finishJob(j.ID, model.StateFailed, 1, 0, 0, 0, reason, "", host)
		return true
	}
	if err != nil {
		cleanup()
		switch {
		case c.isStopping():
			// The coordinator is restarting: the next one sends the job back
			// to the queue, with nothing counted against the host.
		case linkLost && c.workerRestarted(host):
			c.backToQueueAfterRestart(j, host, logFile)
		default:
			c.handleInfraFailure(j, host, "Windows VM: "+err.Error(), 0)
		}
		return true
	}
	defer cleanup()
	if linked, away := c.waitVMLinked(ctx, name, host, WinVMBootTimeout); !linked {
		if ctx.Err() == nil {
			why := fmt.Sprintf("the Windows VM's worker didn't dial in within %s", WinVMBootTimeout)
			if away > 0 {
				why += fmt.Sprintf(" (and %s more while %s was offline)", away.Round(time.Second), machineLabelFor(host))
			}
			c.handleInfraFailure(j, host, why, 0)
		}
		return true
	}
	vm, ok, _ := c.store.GetMachine(name)
	for i := 0; i < 20 && (!ok || vm.OS == ""); i++ {
		time.Sleep(250 * time.Millisecond)
		vm, ok, _ = c.store.GetMachine(name)
	}
	fmt.Fprintf(logFile, "takt: the Windows VM on %s is up after %.0fs (takt %s on Windows); running the job there\n", machineLabelFor(host), time.Since(start).Seconds()-started.SetupSec, vm.Version)
	if j.SnapshotRef != "" && j.RepoID != "" {
		if err := c.shipBundle(ctx, vm, j); err != nil {
			c.handleInfraFailure(j, host, "ship git bundle to the Windows VM: "+err.Error(), 0)
			return true
		}
		req.RemoteGitURL = ""
	}
	if j.Canary != "" {
		// The VM's worker is a fresh one: it needs the staged build too, as
		// the host did, or a canary job could never run on Windows.
		if err := c.fetchCanary(ctx, vm, j.Canary, j.Labels); err != nil {
			c.handleInfraFailure(j, host, "canary build on the Windows VM: "+err.Error(), 0)
			return true
		}
	}
	if !c.grantLaunch(&j, host, name, false) {
		return true
	}
	if err := c.sendStart(ctx, &j, vm, name, req); err != nil {
		c.handleInfraFailure(j, host, "start on the Windows VM: "+err.Error(), 0)
		return true
	}
	c.launchTaken(&j)
	c.tokens.markStarted(name)
	_ = closeLog()
	c.attachAndFinish(j, vm, 0, capMem)
	return true
}

// WorkerRestartWait is how long a host whose link dropped mid-start has to
// come back as a restarted worker (an update) for the attempt to count as
// lost to Takt rather than to the host.
var WorkerRestartWait = 90 * time.Second

// workerRestarted says whether host's worker came back as another process
// after its link dropped: Takt updated or restarted it, so what it ran
// was lost to Takt itself, not to the machine.
func (c *Coordinator) workerRestarted(host model.Machine) bool {
	deadline := time.Now().Add(WorkerRestartWait)
	for {
		if m, ok, _ := c.store.GetMachine(host.Name); ok && m.Online && m.Version != "" && m.Version != host.Version {
			return true
		}
		if time.Now().After(deadline) || c.isStopping() {
			return false
		}
		time.Sleep(2 * time.Second)
	}
}

// backToQueueAfterRestart sends j back to the queue after Takt itself ended
// its attempt on host (a worker update cut off the build of its Windows
// image): a new attempt, with no failure counted against the host and no
// retry used, so the host may take it again.
func (c *Coordinator) backToQueueAfterRestart(j model.Job, host model.Machine, logFile io.Writer) {
	if ok, proof := c.mayRunAgain(&j, 0); !ok {
		c.interrupt(j, host, machineLabelFor(host)+"'s worker restarted while starting this job's VM", proof, 0)
		return
	}
	c.mu.Lock()
	cur, ok, _ := c.store.GetJob(j.ID)
	if !ok || cur.State != model.StateRunning || cur.Attempt() != j.Attempt() {
		c.mu.Unlock()
		return
	}
	backToQueue(&cur)
	cur.SetupSec, cur.Step = 0, ""
	_ = c.store.SaveJob(cur)
	c.mu.Unlock()
	fmt.Fprintf(logFile, "\ntakt: %s's worker restarted (a Takt update) while starting this job's VM, so it went back to the queue\n", machineLabelFor(host))
	c.triggerTick()
}

// WinVMHostAwayMax bounds how long a job's VM waits, on top of its boot
// budget, for a host that went offline while it booted.
var WinVMHostAwayMax = 15 * time.Minute

// waitVMLinked waits for the worker in a job's VM on host to dial in. Its
// budget counts only while host is connected: the VM reaches the
// coordinator through host's network, so a host whose network drops (a
// laptop's USB Ethernet resetting) holds its VM's worker back too, and
// that worker keeps dialing until it is back. It says how long host was
// away meanwhile.
func (c *Coordinator) waitVMLinked(ctx context.Context, name string, host model.Machine, budget time.Duration) (bool, time.Duration) {
	var used, away time.Duration
	last := time.Now()
	for {
		if c.hub.Connected(name) {
			return true, away
		}
		now := time.Now()
		if c.hub.Connected(host.Name) {
			used += now.Sub(last)
		} else {
			away += now.Sub(last)
		}
		last = now
		if used >= budget || away >= WinVMHostAwayMax {
			return false, away
		}
		select {
		case <-ctx.Done():
			return false, away
		case <-time.After(waitVMLinkedTick):
		}
	}
}

// waitVMLinkedTick is how often waitVMLinked looks; tests shorten it.
var waitVMLinkedTick = time.Second

// setSetupSec records how long j's project image took to build (or may
// take, while it builds), which its timeout doesn't count, and the step
// the dashboard shows meanwhile, and returns j with them.
func (c *Coordinator) setSetupSec(j model.Job, sec float64, step string) model.Job {
	j.SetupSec, j.Step = sec, step
	c.mu.Lock()
	defer c.mu.Unlock()
	if cur, ok, _ := c.store.GetJob(j.ID); ok && cur.State == model.StateRunning && cur.Attempt() == j.Attempt() {
		cur.SetupSec, cur.Step = sec, step
		_ = c.store.SaveJob(cur)
	}
	return j
}

// stopWindowsVM has host destroy the VM of a job's attempt and delete its
// disks.
func (c *Coordinator) stopWindowsVM(host model.Machine, jobID string, attempt int) {
	if c.stopWinVMFn != nil {
		c.stopWinVMFn(host, jobID, attempt)
		return
	}
	if c.hub == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := c.hub.Call(ctx, host.Name, []string{"windows-vm", "stop", jobID, strconv.Itoa(attempt)}, nil, nil, nil); err != nil {
		// Its reaper destroys it once the host answers: the attempt is over.
		fmt.Fprintf(os.Stderr, "takt: destroying job %s's Windows VM on %s: %v\n", jobID, host.Name, err)
	}
}

// endWindowsVM ends the VM of a job's attempt: its worker (name) is
// forgotten, its token stops working, and host (when known) destroys the
// VM and its overlay.
func (c *Coordinator) endWindowsVM(name, host, jobID string, attempt int) {
	c.tokens.drop(name)
	if c.hub != nil {
		c.hub.Drop(name)
	}
	_ = c.store.DeleteMachine(name)
	if host == "" {
		return // a token from before hosts were recorded: the host's reaper takes the VM
	}
	h, ok, _ := c.store.GetMachine(host)
	if !ok {
		return
	}
	c.stopWindowsVM(h, jobID, attempt)
}

// currentAttempt says whether attempt is the one job runs now.
func (c *Coordinator) currentAttempt(jobID string, attempt int) bool {
	j, ok, _ := c.store.GetJob(jobID)
	return ok && j.State == model.StateRunning && j.Attempt() == attempt
}

// reconcileWindowsVMs ends every job VM whose attempt isn't its job's
// current running one (a coordinator restart, a retry elsewhere, or a
// cleanup that never ran left it behind), and forgets their workers. It
// sees only this coordinator's VMs: those it minted tokens for and whose
// workers joined it. A VM no token names any more is its host's reaper's.
func (c *Coordinator) reconcileWindowsVMs() {
	for _, t := range c.tokens.jobVMs() {
		attempt, ok := winVMAttempt(t.Machine)
		if !ok || !c.currentAttempt(t.Job, attempt) {
			c.endWindowsVM(t.Machine, t.Host, t.Job, attempt)
		}
	}
	machines, err := c.store.ListMachines()
	if err != nil {
		return
	}
	for _, m := range machines {
		if m.EphemeralJob == "" {
			continue
		}
		if attempt, ok := winVMAttempt(m.Name); ok && c.currentAttempt(m.EphemeralJob, attempt) {
			continue
		}
		c.endWindowsVM(m.Name, "", m.EphemeralJob, 0)
	}
}

// reattachWindowsVM picks up, after a coordinator restart, j running in a
// Windows VM: once the VM's worker dials in again (it keeps its token), the
// coordinator attaches to the job there from where its log left off, as it
// does on any joined machine, and the VM goes when the job ends. An attempt
// the restart caught before the job started on the VM's worker (booting,
// shipping the checkout), or whose worker doesn't come back within
// LinkReattachWait, is lost: lostWindowsVMAttempt.
func (c *Coordinator) reattachWindowsVM(j model.Job, capMem int) {
	name := winVMMachine(j)
	tok, ok := c.tokens.vmToken(name)
	if !ok || !tok.Started {
		c.lostWindowsVMAttempt(j)
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		select {
		case <-c.stopCh:
			cancel()
		case <-ctx.Done():
		}
	}()
	linked := c.waitLinked(ctx, name, LinkReattachWait)
	cancel()
	if c.isStopping() {
		return
	}
	if !c.currentAttempt(j.ID, j.Attempt()) {
		c.endWindowsVM(name, j.Machine, j.ID, j.Attempt()) // cancelled while its worker was away
		return
	}
	vm, ok, _ := c.store.GetMachine(name)
	if !linked || !ok {
		c.lostWindowsVMAttempt(j)
		return
	}
	defer func() {
		if !c.isStopping() {
			c.endWindowsVM(name, j.Machine, j.ID, j.Attempt())
		}
	}()
	c.attachAndFinish(j, vm, readAttachOffset(j.LogPath), capMem)
}

// lostWindowsVMAttempt ends the attempt of j that ran in a Windows VM when
// the coordinator stopped: the coordinator drove it (booting the VM,
// shipping the checkout, attaching to its worker), so nothing can pick it
// up again. Its VM goes, and j goes back to the queue on a new attempt
// with no retry counted, as when its machine is stopped.
func (c *Coordinator) lostWindowsVMAttempt(j model.Job) {
	if ok, proof := c.mayRunAgain(&j, 0); !ok {
		if h, found, _ := c.store.GetMachine(j.Machine); found && !c.isStopping() {
			c.interrupt(j, h, "the coordinator restarted and couldn't pick this job up again in its Windows VM", proof, 0)
			c.endWindowsVM(winVMMachine(j), j.Machine, j.ID, j.Attempt())
		}
		return
	}
	c.endWindowsVM(winVMMachine(j), j.Machine, j.ID, j.Attempt())
	c.mu.Lock()
	cur, ok, _ := c.store.GetJob(j.ID)
	if !ok || cur.State != model.StateRunning || cur.Attempt() != j.Attempt() {
		c.mu.Unlock()
		return
	}
	host := cur.Machine
	backToQueue(&cur)
	err := c.store.SaveJob(cur)
	c.mu.Unlock()
	if err != nil {
		return
	}
	if f, err := os.OpenFile(j.LogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
		_, _ = fmt.Fprintf(joblog.Notes(f), "\ntakt: the coordinator restarted and couldn't pick this job up again in its Windows VM on %s, so it went back to the queue\n", host)
		_ = f.Close()
	}
	_ = os.Remove(attachOffsetPath(j.LogPath))
	fmt.Fprintf(os.Stderr, "takt: job %s's Windows VM on %s ended with the coordinator's restart; it went back to the queue\n", j.ID, host)
	c.triggerTick()
}

// --- The Windows image's build lease -----------------------------------

// winLease is who builds the image of one architecture.
type winLease struct {
	Format  int       `json:"format"`
	Holder  string    `json:"holder,omitempty"`
	Updated time.Time `json:"updated"`
	Detail  string    `json:"detail,omitempty"`
	Percent int       `json:"percent,omitempty"`
	// Local: the registry can't hold the image, so each host builds its own.
	Local bool `json:"local,omitempty"`
}

// WinLeaseStale is how long a leaseholder may go silent before another
// host may build instead.
var WinLeaseStale = 15 * time.Minute

type winLeases struct {
	mu   sync.Mutex
	path string
	all  map[string]*winLease // by architecture
}

func (c *Coordinator) leases() *winLeases {
	c.winOnce.Do(func() {
		c.win = &winLeases{path: filepath.Join(c.stateDir, "windows-image.json"), all: map[string]*winLease{}}
		if raw, err := os.ReadFile(c.win.path); err == nil {
			_ = json.Unmarshal(raw, &c.win.all)
		}
	})
	return c.win
}

func (l *winLeases) save() {
	raw, _ := json.MarshalIndent(l.all, "", "  ")
	tmp := l.path + ".tmp"
	if os.WriteFile(tmp, raw, 0o600) == nil {
		_ = os.Rename(tmp, l.path)
	}
}

// windowsImageLease answers a host about the Windows image (see
// worker.WinLeaseRequest): pull it, build it, wait for the leaseholder, or
// nothing at all for a machine someone stopped using.
func (c *Coordinator) windowsImageLease(from string, req worker.WinLeaseRequest, now time.Time) worker.WinLeaseReply {
	m, _, _ := c.store.GetMachine(from)
	l := c.leases()
	l.mu.Lock()
	defer l.mu.Unlock()
	lease := l.all[req.Arch]
	if lease == nil || lease.Format != req.Format {
		lease = &winLease{Format: req.Format}
		l.all[req.Arch] = lease
	}
	defer l.save()
	tag := worker.WinImageTag(req.Format, req.Arch)
	switch req.Op {
	case "ask":
		if m.Paused() {
			return worker.WinLeaseReply{Action: "stop", Why: "stopped"}
		}
		if !m.WindowsVMsOn() {
			return worker.WinLeaseReply{Action: "stop", Why: "Windows VMs are off"}
		}
		if c.registry != nil && c.registry.HasTag(worker.WinImageRepo, tag) {
			return worker.WinLeaseReply{Action: "pull", Tag: tag}
		}
		if req.PullOnly {
			// A Windows host only pulls: it waits for a KVM host's build.
			switch {
			case c.registry == nil || lease.Local:
				return worker.WinLeaseReply{Action: "wait", Why: "the coordinator's registry can't hold it, and a Windows host can't build it (a Linux host with KVM builds it)"}
			case lease.Holder != "" && lease.Holder != from && now.Sub(lease.Updated) < WinLeaseStale:
				return worker.WinLeaseReply{Action: "wait", Holder: lease.Holder, Detail: lease.Detail, Percent: lease.Percent}
			}
			return worker.WinLeaseReply{Action: "wait", Why: "no Linux host with KVM and Windows VMs on has built it yet; one builds it and shares it"}
		}
		if lease.Local {
			return worker.WinLeaseReply{Action: "build"}
		}
		if lease.Holder != "" && lease.Holder != from && now.Sub(lease.Updated) < WinLeaseStale {
			return worker.WinLeaseReply{Action: "wait", Holder: lease.Holder, Detail: lease.Detail, Percent: lease.Percent}
		}
		lease.Holder, lease.Updated, lease.Detail, lease.Percent = from, now, "", 0
		return worker.WinLeaseReply{Action: "build"}
	case "progress":
		if !m.WindowsVMsOn() {
			return worker.WinLeaseReply{Action: "stop", Why: "Windows VMs are off"}
		}
		if lease.Holder == "" || lease.Holder == from || now.Sub(lease.Updated) >= WinLeaseStale {
			lease.Holder, lease.Updated, lease.Detail, lease.Percent = from, now, req.Detail, req.Percent
		}
		return worker.WinLeaseReply{Action: "ok"}
	case "share":
		if c.registry == nil {
			lease.Local = true
			return worker.WinLeaseReply{Action: "ok", Why: "the coordinator has no registry"}
		}
		if !c.registry.Fits(uint64(max(req.Size, 0))) {
			lease.Local = true
			return worker.WinLeaseReply{Action: "ok", Why: "its registry's disk would go under its free-space reserve"}
		}
		lease.Holder, lease.Updated = from, now
		return worker.WinLeaseReply{Action: "ok", Share: true}
	case "done", "failed":
		if lease.Holder == from {
			lease.Holder, lease.Detail, lease.Percent = "", "", 0
		}
		return worker.WinLeaseReply{Action: "ok"}
	case "ready":
		_ = c.store.DismissEventsOf(from, "image")
		return worker.WinLeaseReply{Action: "ok"}
	case "project":
		// A project's Windows image: pull it when another host shared it,
		// else build it, and share it after when another host could use it.
		if req.Key == "" {
			return worker.WinLeaseReply{Action: "build"}
		}
		if c.registry != nil && c.registry.HasTag(worker.WinProjectRepo(req.Key), worker.WinProjectTag(req.Key, req.Arch)) {
			return worker.WinLeaseReply{Action: "pull", Tag: worker.WinProjectTag(req.Key, req.Arch)}
		}
		return worker.WinLeaseReply{Action: "build", Share: c.registry != nil && c.windowsVMHosts(from) > 0}
	case "project-share":
		switch {
		case c.registry == nil:
			return worker.WinLeaseReply{Action: "ok", Why: "the coordinator has no registry"}
		case !c.registry.Fits(uint64(max(req.Size, 0))):
			return worker.WinLeaseReply{Action: "ok", Why: "its registry's disk would go under its free-space reserve"}
		}
		return worker.WinLeaseReply{Action: "ok", Share: true}
	}
	return worker.WinLeaseReply{Action: "ok"}
}

// windowsVMHosts counts the machines other than from that have Windows
// VMs on: the hosts a project's Windows image is worth sharing with.
func (c *Coordinator) windowsVMHosts(from string) int {
	ms, _ := c.store.ListMachines()
	n := 0
	for _, m := range ms {
		if m.Name != from && m.EphemeralJob == "" && m.WindowsVMsOn() && !m.Paused() {
			n++
		}
	}
	return n
}

// --- Events -------------------------------------------------------------

// WorkerEvent is what a worker reports for the event log (POST /worker/event).
type WorkerEvent struct {
	Machine   string    `json:"machine,omitempty"` // filled in from the worker's token
	Kind      string    `json:"kind"`
	Text      string    `json:"text"`
	At        time.Time `json:"at,omitempty"`
	Retryable bool      `json:"retryable,omitempty"`
}

func (c *Coordinator) addEvent(from string, e WorkerEvent) (int64, error) {
	if e.Kind == "" || e.Text == "" {
		return 0, errors.New("an event needs a kind and a text")
	}
	if len(e.Text) > 500 {
		e.Text = e.Text[:500]
	}
	from = c.hostName(from) // a job VM's worker reports for the machine that runs it
	id, err := c.store.AddEvent(model.Event{Machine: from, Kind: e.Kind, Text: e.Text, At: e.At, Retryable: e.Retryable || e.Kind == "image"})
	if err == nil {
		fmt.Fprintf(os.Stderr, "takt: %s: %s\n", from, e.Text)
		c.triggerTick()
	}
	return id, err
}

// retryEvent starts an event's work again on its machine now and hides it.
func (c *Coordinator) retryEvent(id int64) error {
	e, ok, err := c.store.GetEvent(id)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("no event %d", id)
	}
	if !e.Retryable || e.Kind != "image" {
		return fmt.Errorf("event %d can't be retried", id)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := c.hub.Call(ctx, e.Machine, []string{"windows-image-retry"}, nil, nil, nil); err != nil {
		return fmt.Errorf("%s couldn't start the retry: %w", e.Machine, err)
	}
	_ = c.store.DismissEventsOf(e.Machine, e.Kind)
	c.triggerTick()
	return nil
}

// addWindowsRoutes registers the routes workers use for their Windows
// image and events, on the client API (the coordinator's socket, and the
// joined machines' HTTPS with their token).
func (c *Coordinator) addWindowsRoutes(mux *http.ServeMux) {
	from := func(r *http.Request) string {
		if m := clientMachine(r); m != "" {
			return m
		}
		return c.selfName() // the coordinator's own worker, over its socket
	}
	mux.HandleFunc("POST /windows-image", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Takt-Version", model.BuildVersion)
		var req worker.WinLeaseRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Arch == "" {
			http.Error(w, "a lease request needs an op and an arch", http.StatusBadRequest)
			return
		}
		writeJSON(w, c.windowsImageLease(from(r), req, time.Now()), nil)
	})
	mux.HandleFunc("POST /worker/event", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Takt-Version", model.BuildVersion)
		var e WorkerEvent
		if err := json.NewDecoder(r.Body).Decode(&e); err != nil {
			http.Error(w, "bad event", http.StatusBadRequest)
			return
		}
		id, err := c.addEvent(from(r), e)
		writeJSON(w, map[string]any{"id": id}, err)
	})
}
