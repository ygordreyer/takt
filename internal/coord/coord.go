package coord

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"takt.now/takt/internal/joblog"
	"takt.now/takt/internal/link"
	"takt.now/takt/internal/power"
	"takt.now/takt/internal/registry"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/paths"
	"takt.now/takt/internal/sched"
	"takt.now/takt/internal/store"
	"takt.now/takt/internal/worker"
)

const (
	// ProbeInterval is how often each connected machine is probed for its
	// live numbers: every second, as the dashboard redraws.
	ProbeInterval       = 1 * time.Second
	DefaultTimeout      = 3600
	TelemetryHistoryCap = 96 // the last minute and a half at one probe a second
)

// ReconnectGrace is how long a joined machine may stay unconnected after
// the coordinator starts before it shows as offline: its worker dials
// again within seconds.
var ReconnectGrace = 15 * time.Second

type Config struct {
	// CapabilityLog records who changed a machine setting. Defaults to stderr.
	CapabilityLog io.Writer
	StateDir      string
	// RegistryFreeBytes overrides the disk probe before startup collection (test hook).
	RegistryFreeBytes func(string) (uint64, bool)
	// ReapInterval is how often each worker is swept for job processes the
	// coordinator no longer runs. Zero means ReapInterval outside tests and
	// off inside them (so a test never stops this machine's real jobs);
	// negative turns it off.
	ReapInterval time.Duration
	// ReapFn replaces the sweep of one machine (test hook).
	ReapFn func(ctx context.Context, m model.Machine, keep []string, grace time.Duration) ([]string, error)
	// InteractiveFn replaces applying Interactive mode on a machine's worker (test hook).
	InteractiveFn func(ctx context.Context, m model.Machine, on bool) ([]string, error)
	// CapabilitiesFn replaces telling a machine's worker its settings (test hook).
	CapabilitiesFn func(ctx context.Context, m model.Machine, caps worker.Capabilities) error
}

const (
	// ReapInterval is how often workers are swept for orphaned job processes.
	ReapInterval = time.Minute
	// ReapGrace keeps the reaper away from attempts younger than this, so a
	// job dispatched after the sweep's snapshot of running jobs is never hit.
	ReapGrace = 2 * time.Minute
)

// DefaultStateDir is Takt's state directory on this OS (TAKT_STATE_DIR
// moves it); see internal/paths.
func DefaultStateDir() string { return paths.StateDir() }

func SocketPath(stateDir string) string {
	if stateDir == "" {
		stateDir = DefaultStateDir()
	}
	return filepath.Join(paths.SocketDir(stateDir), "coord.sock")
}

type Coordinator struct {
	capabilityLog     io.Writer
	membershipMu      sync.Mutex                                             // serialize worker replacement with removal
	upgrading         sync.Map                                               // worker name -> deadline for a package install across a restart
	seatAsk           map[string]seatQuestion                                // attempt key -> when its machine is asked again (seats.go)
	goneFn            func(model.SeatGrant) (worker.GoneResult, error)       // test hook for the gone call
	toolsAsked        map[string]time.Time                                   // machine -> when it was asked about programs (tools.go)
	toolsFn           func(model.Machine, []string) (map[string]bool, error) // test hook for the tools call
	labelSends        sync.Map                                               // machine name -> *sync.Mutex: one accept list send at a time
	capabilitiesSends sync.Map                                               // machine name -> *sync.Mutex: one settings send at a time
	interactiveSends  sync.Map                                               // machine name -> *sync.Mutex: one Interactive update at a time
	shipTurns         sync.Map                                               // repo ID and machine name -> chan struct{}: one bundle to a machine at a time
	win               *winLeases                                             // the Windows image's build lease (windows.go)
	winOnce           sync.Once
	stateDir          string
	memPolicyMu       sync.Mutex
	memPolicy         MemorySettings // as last read (memsettings.go)
	// alwaysKeepArtifacts: artifacts always wait for their client, as on a
	// system install (artifacts.go; tests set it).
	alwaysKeepArtifacts bool
	id                  string // CoordinatorID: names the jobs this coordinator starts, so its reaper stops only those
	logsDir             string
	store               *store.Store
	hub                 *link.Hub
	tokens              *tokenStore
	linkCert            tls.Certificate
	linkPin             string
	linkPort            string
	registry            *registry.Server
	wokeAt              map[string]time.Time // when Takt last sent a machine a wake packet
	lidReportAt         map[string]time.Time // when a machine's worker last reported its lid (lid.go)
	lastBusy            map[string]time.Time // when a machine last ran a job, for auto-sleep
	powerBusy           map[string]bool
	sleepFn             func(name string) error // tests replace Sleep and Wake in the power tick
	wakeFn              func(ctx context.Context, name string) (time.Duration, error)
	uploadsMu           sync.Mutex
	uploads             map[*upload]bool // snapshots arriving now
	mu                  sync.Mutex
	borrows             map[string]borrower             // job -> the seats it gets from a job it runs in, from the last tick (seatinside.go)
	stuckInside         map[string]bool                 // jobs waiting for room that only jobs waiting for them could make, from the last tick
	held                map[string]string               // job -> why it waits for a machine being woken, from the last tick
	wakeSince           map[string]time.Time            // when Takt began waking an asleep machine for work
	wokeFor             map[string]map[string]time.Time // machine -> queued job Takt woke it for -> when
	connectedAt         map[string]time.Time            // when a machine's worker last dialed in
	sawFresh            map[string]bool                 // a scheduling pass ran with the probe from after it dialed in
	cancels             map[string]context.CancelFunc
	runDone             map[string]chan struct{}                                              // job attempt -> closed when the goroutine running it returns
	requeueing          map[string]string                                                     // job -> why it waits: its stopped machine is still ending its last run
	ending              map[string]model.Job                                                  // run -> a stopped job whose processes are still ending on its machine (ending.go)
	shedAt              map[string]time.Time                                                  // machine -> when Takt last sent a job back from it to free memory
	stopFn              func(m model.Machine, jobID string)                                   // tests replace stopping a job on a worker
	revokeFn            func(machine, jobID string, attempt int) (worker.RevokeResult, error) // tests replace asking a worker

	stopWinVMFn     func(host model.Machine, jobID string, attempt int) // tests replace destroying a Windows job's VM
	waiters         map[string][]chan model.Job
	unsaved         map[string]model.Job // terminal jobs awaiting disk space, under c.mu
	writeHold       time.Time
	sealedSecrets   map[string]map[string]string
	interactiveFn   func(ctx context.Context, m model.Machine, on bool) ([]string, error) // tests replace applying Interactive mode on a machine
	capabilitiesFn  func(ctx context.Context, m model.Machine, caps worker.Capabilities) error
	draining        bool
	pairs           pairings // machines asking to join through the installer (pair.go)
	tunnels         tunnels  // reverse SSH tunnels to machines that can't reach this one (tunnel.go)
	drainGen        int      // which drain draining belongs to, so an old one's timer lifts nothing newer
	stopping        bool
	startedAt       time.Time
	alone           map[string]aloneJob // jobs nobody waits for, though someone should (callers.go)
	reapInterval    time.Duration
	reapFn          func(ctx context.Context, m model.Machine, keep []string, grace time.Duration) ([]string, error)
	probing         map[string]bool                                                   // machines with a probe under way
	linkDroppedAt   map[string]time.Time                                              // when markOffline last saw each machine's link drop
	probeFn         func(ctx context.Context, m model.Machine) (model.Machine, error) // tests replace probing a worker
	telemetryLatest map[string]*model.MachineTelemetry
	telemetryHist   map[string][]model.TelemetryPoint
	tickCh          chan struct{}
	stopCh          chan struct{}
}

func New(cfg Config) (*Coordinator, error) {
	if cfg.CapabilityLog == nil {
		cfg.CapabilityLog = os.Stderr
	}
	if cfg.StateDir == "" {
		cfg.StateDir = DefaultStateDir()
	}
	logsDir := filepath.Join(cfg.StateDir, "logs")
	if err := os.MkdirAll(logsDir, 0o755); err != nil {
		return nil, err
	}
	st, err := store.Open(filepath.Join(cfg.StateDir, "takt.db"))
	if err != nil {
		return nil, err
	}
	dropStaleBuilds()
	c := &Coordinator{
		capabilityLog:   cfg.CapabilityLog,
		stateDir:        cfg.StateDir,
		id:              CoordinatorID(cfg.StateDir),
		logsDir:         logsDir,
		store:           st,
		seatAsk:         map[string]seatQuestion{},
		toolsAsked:      map[string]time.Time{},
		cancels:         map[string]context.CancelFunc{},
		runDone:         map[string]chan struct{}{},
		requeueing:      map[string]string{},
		shedAt:          map[string]time.Time{},
		waiters:         map[string][]chan model.Job{},
		sealedSecrets:   map[string]map[string]string{},
		startedAt:       time.Now(),
		reapInterval:    reapInterval(cfg.ReapInterval),
		reapFn:          cfg.ReapFn,
		interactiveFn:   cfg.InteractiveFn,
		capabilitiesFn:  cfg.CapabilitiesFn,
		probing:         map[string]bool{},
		telemetryLatest: map[string]*model.MachineTelemetry{},
		telemetryHist:   map[string][]model.TelemetryPoint{},
		tickCh:          make(chan struct{}, 1),
		stopCh:          make(chan struct{}),
	}
	c.loadSealed()
	c.relocateLogs()
	c.recoverUnsaved()
	c.tokens = &tokenStore{path: filepath.Join(cfg.StateDir, "tokens.json")}
	c.hub = &link.Hub{Auth: c.authorizeWorker, Credential: c.tokens.credential, OnConnect: c.linkConnected, OnDisconnect: c.linkDisconnected, Name: c.selfName}
	if cert, pin, err := link.LoadOrCreateCert(cfg.StateDir); err == nil {
		c.linkCert, c.linkPin = cert, pin
	} else {
		fmt.Fprintf(os.Stderr, "takt: no certificate for worker links: %v\n", err)
	}
	c.setUpRegistry(cfg)
	return c, nil
}

func (c *Coordinator) recordTelemetry(m model.Machine) {
	pt := model.TelemetryPoint{
		TS:     time.Now().UnixMilli(),
		MemPSI: m.MemPSI,
	}
	if m.MemTotalMB > 0 {
		used := m.MemTotalMB - m.MemAvailMB
		if used < 0 {
			used = 0
		}
		pt.MemUsedPct = float64(used) / float64(m.MemTotalMB) * 100.0
	}
	if m.Telemetry != nil {
		pt.CPUUser = m.Telemetry.CPUUserPct
		pt.CPUSys = m.Telemetry.CPUSysPct
		pt.DiskReadBPS = m.Telemetry.DiskReadBPS
		pt.DiskWriteBPS = m.Telemetry.DiskWriteBPS
		pt.NetRxBPS = m.Telemetry.NetRxBPS
		pt.NetTxBPS = m.Telemetry.NetTxBPS
	} else {
		pt.CPUUser = m.CPUUsePct
	}
	if len(m.GPUs) > 0 {
		pt.GPUUtil = float64(m.GPUs[0].UtilPct)
		if m.GPUs[0].MemMB > 0 {
			pt.GPUVramPct = float64(m.GPUs[0].MemUsedMB) / float64(m.GPUs[0].MemMB) * 100.0
		}
	}

	c.mu.Lock()
	if m.Telemetry != nil {
		cp := *m.Telemetry
		c.telemetryLatest[m.Name] = &cp
	}
	h := append(c.telemetryHist[m.Name], pt)
	if len(h) > TelemetryHistoryCap {
		h = h[len(h)-TelemetryHistoryCap:]
	}
	c.telemetryHist[m.Name] = h
	c.mu.Unlock()
}

func (c *Coordinator) Close() {
	c.mu.Lock()
	c.stopping = true
	cancels := make([]context.CancelFunc, 0, len(c.cancels))
	for _, fn := range c.cancels {
		cancels = append(cancels, fn)
	}
	c.mu.Unlock()
	for _, fn := range cancels {
		fn()
	}
	close(c.stopCh)
	_ = c.store.Close()
}

func (c *Coordinator) isStopping() bool {
	c.mu.Lock()
	s := c.stopping
	c.mu.Unlock()
	return s
}

// reattachRunningJobs resumes log streaming and result collection for the
// jobs left running on machine (every machine when it is "") across a
// coordinator restart: they kept running on their workers.
func (c *Coordinator) reattachRunningJobs(machine string) {
	running, err := c.store.ListJobsByStates(model.StateRunning)
	if err != nil {
		return
	}
	for _, j := range running {
		if j.AttachedTo != "" {
			continue // it ends with the job it shares, which is reattached
		}
		c.mu.Lock()
		_, ended := c.unsaved[j.ID]
		c.mu.Unlock()
		if ended {
			continue
		}
		if c.tokens.ephemeralJob(winVMMachine(j)) == j.ID {
			// It runs in a Windows VM, not on its host: attach there once
			// the VM's worker is back (once, at the coordinator's start).
			if machine == "" {
				go c.reattachWindowsVM(j, jobCapMem(j))
			}
			continue
		}
		if machine != "" && j.Machine != machine {
			continue
		}
		if machine == "" && j.Machine == legacyLocal {
			continue // reattached once the coordinator's own worker joins (adoptLegacyLocal)
		}
		m, ok, _ := c.store.GetMachine(j.Machine)
		if !ok {
			continue
		}
		go c.attachAndFinish(j, m, readAttachOffset(j.LogPath), jobCapMem(j))
	}
}

// memCapOrigin says how j came by its memory cap capMem, for the worker to
// tell a job stuck at it why it had that cap: what it asked with --mem, or
// that it asked nothing and got the default (or a size learned from its
// earlier runs). "" when Takt chose it otherwise (a retry after a cap hit,
// a clamp to what a machine has free).
func memCapOrigin(j model.Job, capMem int, history map[string]model.HistoryStats) (origin string, askedMB int) {
	if strings.HasPrefix(j.Reason, "retrying with ") && strings.Contains(j.Reason, "memory cap") {
		return "", 0 // Takt raised its ask after a cap hit
	}
	if j.Needs.MemMB > 0 {
		return worker.MemAsked, j.Needs.MemMB
	}
	if learned, _, _, _ := sched.LearnedNeeds(j, history); learned > 0 {
		return worker.MemLearned, 0
	}
	if similar, _, _ := sched.SimilarNeeds(j, history); similar > 0 {
		return worker.MemLearned, 0
	}
	if capMem == sched.DefaultMemMB {
		return worker.MemDefault, 0
	}
	return "", 0
}

// jobCapMem is the memory cap a running job was started with.
func jobCapMem(j model.Job) int {
	if j.MemLimitMB > 0 {
		return j.MemLimitMB
	}
	if capMem := max(j.Needs.MemMB, j.ReservedMemMB); capMem > 0 {
		return capMem
	}
	return sched.DefaultMemMB
}

// CoordinatorID names the coordinator whose state is stateDir. It is made
// once and kept in the state directory, so it survives restarts and
// deploys, and differs for every other coordinator on the machine (a test
// or staged one with a state directory of its own). Jobs carry it to their
// worker; the reaper stops only the jobs its own coordinator started. An
// empty id (the state directory is unwritable) leaves that check to the
// worker's runtime directories alone.
func CoordinatorID(stateDir string) string {
	path := filepath.Join(stateDir, "coordinator-id")
	if raw, err := os.ReadFile(path); err == nil {
		if id := strings.TrimSpace(string(raw)); id != "" {
			return id
		}
	}
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	id := hex.EncodeToString(b)
	if err := os.WriteFile(path, []byte(id+"\n"), 0o600); err != nil {
		return ""
	}
	return id
}

func reapInterval(configured time.Duration) time.Duration {
	if configured != 0 {
		return configured
	}
	if strings.HasSuffix(strings.TrimSuffix(os.Args[0], ".exe"), ".test") {
		return -1
	}
	return ReapInterval
}

// reapAllMachines asks every online machine to stop job attempts the
// coordinator no longer considers running there: cancelled or failed-fast
// jobs whose stop never reached the worker, attempts left behind when a job
// failed over to another machine, and daemons a finished job left in its
// scope once FinishedKeep has passed. The keep list is every attempt of a job that is not terminal,
// which includes everything reattachRunningJobs adopted (it runs first).
// FinishedKeep is how long the reaper leaves a finished job's leftovers alone.
var FinishedKeep = 6 * time.Hour

func (c *Coordinator) reapAllMachines() {
	machines, err := c.store.ListMachines()
	if err != nil {
		return
	}
	keep, ok := c.reapKeep()
	if !ok {
		return // never sweep without knowing what runs
	}
	var wg sync.WaitGroup
	for _, m := range machines {
		if !m.Online {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.reapMachine(m, keep[m.Name])
		}()
	}
	wg.Wait()
}

// reapJustConnected sweeps a machine as soon as its worker dials in, so a
// run it kept while it slept or was away (its job since moved elsewhere,
// or cancelled) stops at once instead of at the next sweep.
func (c *Coordinator) reapJustConnected(name string) {
	if c.reapInterval <= 0 {
		return // the reaper is off (tests)
	}
	m, found, _ := c.store.GetMachine(name)
	keep, ok := c.reapKeep()
	if !found || !ok {
		return
	}
	c.reapMachine(m, keep[name])
}

// reapKeep is, per machine, the attempts the reaper leaves alone: every
// attempt of a job that is not terminal, and of one that ended normally
// within FinishedKeep.
func (c *Coordinator) reapKeep() (map[string][]string, bool) {
	live, err := c.store.ListJobsByStates(model.StateQueued, model.StateRunning)
	if err != nil {
		return nil, false
	}
	// Containers a job that ended normally left behind (a shared Postgres a
	// --here CI started for its siblings) live for FinishedKeep, so jobs
	// still using them aren't cut off; cancelled and lost jobs go at once.
	// Its processes ended with it (leftovers_unix.go in worker).
	if done, err := c.store.ListJobsEndedSince(time.Now().Add(-FinishedKeep), model.StateDone, model.StateFailed); err == nil {
		live = append(live, done...)
	}
	keep := map[string][]string{}
	for _, j := range live {
		if j.Machine != "" {
			keep[j.Machine] = append(keep[j.Machine], worker.AttemptKey(j.ID, j.Attempt()))
		}
	}
	return keep, true
}

// reapMachine asks m's worker to stop this coordinator's job attempts that
// keep doesn't hold.
func (c *Coordinator) reapMachine(m model.Machine, keep []string) {
	// A Windows job's VM runs only its job, kept under its host's name,
	// and goes with it: never reap there.
	if m.EphemeralJob != "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var reaped []string
	var err error
	switch {
	case c.reapFn != nil:
		reaped, err = c.reapFn(ctx, m, keep, ReapGrace)
	default:
		var res worker.ReapResult
		res, err = c.remoteFor(m).ReapJobs(ctx, keep, c.runningAttempts(), ReapGrace, c.id)
		reaped = res.Reaped
	}
	if err == nil && len(reaped) > 0 {
		fmt.Fprintf(os.Stderr, "takt: reaped orphaned job attempts on %s: %s\n", m.Name, strings.Join(reaped, ", "))
	}
}

func (c *Coordinator) triggerTick() {
	select {
	case c.tickCh <- struct{}{}:
	default:
	}
}

// StartLoops runs the background scheduler, reattaches running jobs, and starts the machine prober.
func (c *Coordinator) StartLoops() {
	c.migrateCapabilities()
	c.reattachRunningJobs("")
	// Job VMs a restart or an attempt's end left behind go now, not at the
	// reaper's first round.
	go c.reconcileWindowsVMs()
	go func() {
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-c.stopCh:
				return
			case <-c.tickCh:
				c.scheduleTick()
			case <-t.C:
				c.scheduleTick()
			}
		}
	}()
	go func() {
		t := time.NewTicker(pruneEvery)
		defer t.Stop()
		for {
			c.prune()
			select {
			case <-c.stopCh:
				return
			case <-t.C:
			}
		}
	}()
	go func() {
		t := time.NewTicker(seatSettleEvery)
		defer t.Stop()
		for {
			select {
			case <-c.stopCh:
				return
			case <-t.C:
				c.settleSeats()
			}
		}
	}()
	if c.reapInterval > 0 {
		go func() {
			t := time.NewTicker(c.reapInterval)
			defer t.Stop()
			for {
				select {
				case <-c.stopCh:
					return
				case <-t.C:
					c.reapAllMachines()
					c.reconcileWindowsVMs()
				}
			}
		}()
	}
	go func() {
		t := time.NewTicker(ProbeInterval)
		defer t.Stop()
		c.probeAllMachines()
		for {
			select {
			case <-c.stopCh:
				return
			case <-t.C:
				c.probeAllMachines()
			}
		}
	}()
}

func (c *Coordinator) probeAllMachines() {
	machines, err := c.store.ListMachines()
	if err != nil {
		return
	}
	var wg sync.WaitGroup
	for _, m := range machines {
		linkUp := time.Now() // before the check: a drop after it wins over the probe
		switch {
		case c.hub.Connected(m.Name):
			c.mu.Lock()
			busy := c.probing[m.Name]
			c.probing[m.Name] = true
			c.mu.Unlock()
			if busy {
				continue // a slow worker still answering the last one
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = c.probeRemoteSince(m, false, linkUp)
				c.mu.Lock()
				delete(c.probing, m.Name)
				c.mu.Unlock()
			}()
		case m.Online && time.Since(c.startedAt) > ReconnectGrace:
			// Not back since the coordinator started.
			c.markOffline(m.Name)
		}
	}
	wg.Wait()
	c.triggerTick()
}

// ProbeTimeout caps how long a connected but busy worker may take to
// answer a probe.
const ProbeTimeout = 15 * time.Second

// probeRemote probes a joined machine and records what it found; fresh has
// it detect its power settings again. A machine that doesn't answer keeps
// its last numbers: while its link is up it is online, only busy.
func (c *Coordinator) probeRemote(m model.Machine, fresh bool) error {
	return c.probeRemoteSince(m, fresh, time.Now())
}

// probeRemoteSince is probeRemote for a caller that saw m's link up at
// linkUp: a drop after that wins over the probe's answer.
func (c *Coordinator) probeRemoteSince(m model.Machine, fresh bool, linkUp time.Time) error {
	ctx, cancel := context.WithTimeout(context.Background(), ProbeTimeout)
	probe := func(ctx context.Context, m model.Machine) (model.Machine, error) {
		return c.remoteFor(m).Probe(ctx, fresh, m.SeatLocks...)
	}
	if c.probeFn != nil {
		probe = c.probeFn
	}
	asked := time.Now()
	updated, err := probe(ctx, m)
	cancel()
	if err == nil {
		c.recordTelemetry(updated)
		updated.Telemetry = nil
		updated.History = nil
		updated.ShutDownAt = m.ShutDownAt
		if updated.Power != nil && m.Power != nil && !power.PlausibleMAC(updated.Power.MAC) && power.PlausibleMAC(m.Power.MAC) {
			// A probe taken while the machine went to sleep can report a
			// placeholder address; keep the one a wake packet reaches.
			updated.Power.MAC, updated.Power.Iface, updated.Power.Broadcast = m.Power.MAC, m.Power.Iface, m.Power.Broadcast
		}
		lidChanged := false
		if cur, ok, _ := c.store.GetMachine(m.Name); ok {
			c.settleAcceptLabels(cur, updated.AcceptLabels, updated.ChecksLabels) // before it shows online
			keepCoordinatorFields(&updated, cur)
			// Its lid, as its worker says it now (an older worker never
			// says closed): this catches a lid report that never arrived.
			// A probe asked before the last lid report may say the lid
			// as it was before it: the report wins.
			closed := updated.LidClosed
			updated.LidClosed = cur.LidClosed
			if !c.lidReportedSince(m.Name, asked) {
				lidChanged = applyLid(&updated, closed, time.Now())
			}
		}
		c.stillAwake(&updated, time.Now())
		decided := settleCapabilities(&updated)
		updated.LastProbeAt = time.Now()
		// Under c.mu, as markOffline: a link that dropped since the caller
		// saw it up wins over the answer. Written after the drop, that
		// answer would show a machine with no link online, and the jobs
		// sent there would fail to start.
		c.mu.Lock()
		// Every caller probes a machine it has stored: one gone now was
		// removed while it answered (takt remove, or a drain that ended
		// in its removal), and written back it would be in the fleet
		// again. Drain and Run jobs here are written under c.mu too: the
		// ones there now win.
		cur, ok, _ := c.store.GetMachine(m.Name)
		if !ok {
			c.mu.Unlock()
			return nil
		}
		updated.AutoSleep, updated.CommandPower = cur.AutoSleep, cur.CommandPower
		if !cur.AsleepSince.Equal(m.AsleepSince) && !lidChanged {
			updated.AsleepSince = cur.AsleepSince
		}
		updated.PausedSince, updated.DrainingSince, updated.RemoveWhenDrained = cur.PausedSince, cur.DrainingSince, cur.RemoveWhenDrained
		if c.linkDroppedAt[m.Name].After(linkUp) {
			updated.Online, updated.OfflineSince = false, c.linkDroppedAt[m.Name]
			if !cur.Online && !cur.OfflineSince.IsZero() {
				updated.OfflineSince = cur.OfflineSince
			}
		} else {
			updated.Online = true
			updated.OfflineSince = time.Time{}
		}
		_ = c.store.UpsertMachine(updated)
		c.mu.Unlock()
		if lidChanged {
			c.lidChanged(updated)
		}
		if decided {
			go c.applyCapabilities(m.Name, false) // decided by this probe: tell it now
		}
	}
	return err
}

// markOffline records that a machine's link is down. Its jobs keep running
// on its worker, and their attach loops pick them up again when it
// reconnects.
func (c *Coordinator) markOffline(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// Even when it already shows offline: a probe asked over a link that
	// came back and dropped again before it answered must not bring it
	// back online (probeRemote).
	if c.linkDroppedAt == nil {
		c.linkDroppedAt = map[string]time.Time{}
	}
	c.linkDroppedAt[name] = time.Now()
	m, ok, _ := c.store.GetMachine(name)
	if !ok || !m.Online {
		return
	}
	m.Online = false
	m.OfflineSince = time.Now()
	_ = c.store.UpsertMachine(m)
}

// CheckAgain probes a machine now, detecting its power settings afresh
// (someone just installed the polkit rule or turned Wake-on-LAN on), and
// returns it as status shows it.
func (c *Coordinator) CheckAgain(name string) (model.MachineStatus, error) {
	m, err := c.resolveMachine(name)
	if err != nil {
		return model.MachineStatus{}, err
	}
	if !m.Online {
		return model.MachineStatus{}, fmt.Errorf("%s is %s; check again once it is back", m.Name, m.MachineState())
	}
	if err := c.probeRemote(m, true); err != nil {
		return model.MachineStatus{}, fmt.Errorf("checking %s: %w", m.Name, err)
	}
	st, err := c.Status()
	if err != nil {
		return model.MachineStatus{}, err
	}
	for _, ms := range st.Machines {
		if ms.Name == m.Name {
			return ms, nil
		}
	}
	return model.MachineStatus{}, fmt.Errorf("no machine named %q", name)
}

// Submit registers a job, handling in-flight dedupe.
func (c *Coordinator) Submit(j model.Job) (model.Job, error) {
	now := time.Now()
	if j.ID == "" {
		j.ID = newJobID()
	}
	if j.Kind == "" {
		j.Kind = normalizeKind(j.Command)
	}
	named := j.Kind != "" && j.Kind != normalizeKind(j.Command)
	j.Family = jobFamily(j)
	c.nameHeld(&j, named)
	if j.NoImage || !j.Here && j.SnapshotRef == "" && j.WorkDir != "" {
		return j, errors.New("missing project snapshot. Update the submitting client and retry from a Git project, or request --here for a local dependency")
	}
	if err := checkWith(&j); err != nil {
		return j, err
	}
	machines, err := c.store.ListMachines()
	if err != nil {
		return j, err
	}
	machines, localOnly, err := submissionMachines(machines, j.Submitter, &j)
	if err != nil {
		return j, err
	}
	if err := c.resolveRerun(&j); err != nil {
		return j, err
	}
	if j.Labels, err = model.ParseLabels(j.Labels...); err != nil {
		return j, err
	}
	if err := c.inheritLabels(&j, machines); err != nil {
		return j, err
	}
	if machines, err = refuseByLabels(machines, j); err != nil {
		return j, err
	}
	if err := c.checkSeats(j); err != nil {
		return j, err
	}
	if err := checkTools(j); err != nil {
		return j, err
	}
	if err := placeByNeeds(&j, c.selfName()); err != nil {
		return j, err
	}
	// Older clients may ship a checkout without selecting a boundary.
	if j.SnapshotRef != "" {
		if err := resolvePlatform(&j, machines, j.WindowsDeclared()); err != nil {
			return j, err
		}
	}
	// Needs left at 0 mean "size me": sched.EffectiveNeeds learns them from
	// history or uses its defaults. Filling them in here made every unsized
	// job look like an explicit 1 core / 512M ask.
	if j.TimeoutSec <= 0 {
		j.TimeoutSec = DefaultTimeout
	}
	// The key is always the coordinator's own (dedupe.go): one a client
	// sent could attach a job to a run of other code.
	j.DedupeKey = dedupeKey(j)
	if len(j.Seats) > 0 && len(j.InsideJobs) > 0 {
		j.DedupeKey = "" // the run it shared might wait for the job it runs in
	}
	if err := refusePin(machines, j); err != nil {
		return j, err
	}
	// A job nothing can ever run is refused, not queued forever.
	machines = c.askForSubmit(machines, j)
	probe := j
	if localOnly && !j.Here {
		// The candidate list already enforces the pin. Check the actual
		// requested capabilities so an impossible job doesn't wait forever.
		probe.Needs.Features = askedFeatures(j.Needs.Features)
	}
	if why := RefuseImpossible(machines, probe); why != "" {
		why += unanswered(machines, j)
		if localOnly {
			return j, fmt.Errorf("%s isn't trusted, so only that machine can run this job: %s", j.Submitter, why)
		}
		return j, errors.New(why)
	}
	if why := refuseNeverRuns(machines, j); why != "" {
		return j, errors.New(why)
	}
	if why := sched.RefuseOversized(machines, j); why != "" {
		return j, errors.New(why)
	}
	// Nor one whose secrets no machine that can run it can open.
	if len(j.SecretNames) > 0 && !j.Here {
		probe := j
		probe.SealedFor = slices.Sorted(maps.Keys(j.SealedSecrets))
		if probe.SealedFor == nil {
			probe.SealedFor = []string{}
		}
		if why := unsealedWhy(machines, probe, true); why != "" {
			return j, errors.New(why)
		}
	}
	j.CreatedAt = now
	j.State = model.StateQueued
	j.LogPath = filepath.Join(c.logsDir, j.ID+".log")

	sealedCopy := j.SealedSecrets
	j.SealedSecrets = nil // Never persist ciphertext or secrets in SQLite.

	c.mu.Lock()
	// A retry may have passed validation first and even started the job.
	if cur, again, err := c.alreadySubmitted(j); again || err != nil {
		c.mu.Unlock()
		return cur, err
	}
	if len(c.unsaved) > 0 || time.Now().Before(c.writeHold) {
		c.mu.Unlock()
		return j, errors.New("the coordinator couldn't save job output. Check its disk space and try again in a minute")
	}
	if len(sealedCopy) > 0 {
		if err := c.keepSealedLocked(j.ID, sealedCopy); err != nil {
			// Still runs if the coordinator stays up; a restart would fail it loudly.
			fmt.Fprintf(os.Stderr, "takt: could not keep job %s's sealed secrets across a restart: %v\n", j.ID, err)
		}
	}
	active, _ := c.store.ListJobsByStates(model.StateQueued, model.StateRunning)

	if localOnly {
		// Never attach to another submitter's jobs.
		active = slices.DeleteFunc(active, func(other model.Job) bool { return other.Submitter != j.Submitter })
	}
	// Check in-flight deduplication.
	if dup, ok := sched.FindInFlightDuplicate(j, active); ok {
		j.AttachedTo = dup.ID
		j.State = dup.State
		j.Machine, j.VM = dup.Machine, dup.VM
		j.LogPath = dup.LogPath
		j.Reason = attachReason(dup)
		_ = c.store.SaveJob(j)
		c.mu.Unlock()
		return j, nil
	}

	// Said now, while its submitter still chooses sizes, not only at the
	// end: an ask far above what this job has used before.
	if hist, err := c.store.LoadHistoryStats(); err == nil {
		j.SizingHint = sched.OverAskHint(j, hist)
	}
	if err := c.store.SaveJob(j); err != nil {
		c.mu.Unlock()
		return model.Job{}, err
	}
	c.mu.Unlock()

	c.triggerTick()
	return j, nil
}

// Why a job its takt run waited for was cancelled, as takt status and the
// dashboard show it on every OS: it said "orphan: submitter pid 8688
// exited" after Ctrl+C.
const (
	// ReasonInterrupted: someone pressed Ctrl+C in its takt run, which
	// said so before it ended.
	ReasonInterrupted = "you stopped it (Ctrl+C)"
	// ReasonWithdrawn: its takt run stopped waiting, and it may run only
	// once, so it was taken out of the queue for its caller to run.
	ReasonWithdrawn = "its takt run stopped waiting before it started"
	// ReasonRunEnded: its takt run ended (closed, killed) before the job
	// did, and nobody else waits for it.
	ReasonRunEnded = "its takt run ended"
)

func (c *Coordinator) scheduleTick() {
	c.mu.Lock()
	c.retryEndsLocked()
	if c.draining || len(c.unsaved) > 0 || time.Now().Before(c.writeHold) {
		c.mu.Unlock()
		return
	}
	machines, err := c.store.ListMachines()
	if err != nil {
		c.mu.Unlock()
		return
	}
	running, err := c.store.ListJobsByStates(model.StateRunning)
	if err != nil {
		c.mu.Unlock()
		return
	}
	queued, _ := c.store.ListJobsByStates(model.StateQueued)
	history, _ := c.store.LoadHistoryStats()
	warm, _ := c.store.WarmImages()
	memory := c.memoryPolicy()

	silent := c.silentCallersLocked(running, queued)

	// Enforce timeouts from original StartedAt and drop running non-detached orphans across restarts.
	var activeRunning []model.Job
	for _, r := range running {
		if d := r.Deadline(); !d.IsZero() && time.Now().After(d) {
			c.cancelLocked(r.ID, fmt.Sprintf("timeout after %ds", r.TimeoutSec), "timeout")
			continue
		}
		if !r.Detached && r.SubmitterPID > 0 && !processAlive(r.SubmitterPID) && time.Since(r.StartedAt) > 5*time.Second {
			c.cancelLocked(r.ID, ReasonRunEnded, "cancelled")
			continue
		}
		if silent[r.ID] != "" && c.endSilentLocked(r, silent[r.ID]) {
			continue
		}
		activeRunning = append(activeRunning, r)
	}
	running = activeRunning
	c.keepPromisesLocked(memory, machines, running, history)

	// Filter out attached duplicates and orphaned queued jobs whose submitter died.
	var realQueued []model.Job
	for _, j := range queued {
		if silent[j.ID] != "" && c.endSilentLocked(j, silent[j.ID]) {
			continue
		}
		if j.AttachedTo != "" {
			continue
		}
		if _, ok := c.requeueing[j.ID]; ok {
			continue // its stopped machine is still ending the last run
		}
		if !j.Detached {
			if j.SubmitterPID > 0 && !processAlive(j.SubmitterPID) {
				j.State = model.StateCancelled
				j.Reason = ReasonRunEnded
				j.WasteCause = "cancelled"
				j.EndedAt = time.Now()
				_ = c.store.SaveJob(j)
				c.releaseAttachedLocked(j)
				c.notifyWaitersLocked(j)
				continue
			}
		}
		realQueued = append(realQueued, j)
	}

	// A job with secrets runs only where a box of them was sealed to; when
	// none of those machines can ever run it, it fails now, not waits.
	c.sealedForLocked(realQueued)
	placeable := realQueued[:0]
	for _, j := range realQueued {
		_, kept := c.sealedSecrets[j.ID]
		if why := unsealedWhy(machines, j, kept); why != "" {
			c.failUnplaceableLocked(j, why, 1)
			continue
		}
		if why := programNowhere(machines, j, history, time.Now()); why != "" {
			c.failUnplaceableLocked(j, why, model.ExitNoProgram)
			continue
		}
		placeable = append(placeable, j)
	}
	c.askToolsForLocked(machines, placeable)
	realQueued, seatless := c.waitForSeatsLocked(placeable, machines, history)
	promise(memory, realQueued, history)

	now := time.Now()
	actions := sched.Plan(sched.Snapshot{
		Now:        now,
		Machines:   machines,
		Running:    c.withEndingLocked(running),
		Queued:     realQueued,
		History:    history,
		WakeGaveUp: c.wakeGaveUpLocked(now),
		WarmImages: warm,
		SlotMemMB:  memory.slotMemMB(),
	})

	machineByName := map[string]model.Machine{}
	for _, m := range machines {
		machineByName[m.Name] = m
	}

	var toLaunch []struct {
		job model.Job
		m   model.Machine
	}
	wakeTargets := map[string]string{}
	c.held = map[string]string{}
	for id, why := range c.requeueing {
		c.held[id] = why
	}
	for id, why := range seatless {
		c.held[id] = why
	}
	for _, act := range actions {
		switch act.Kind {
		case sched.ActionWait:
			c.held[act.JobID] = act.Reason
			wakeTargets[act.JobID] = act.Machine
		case sched.ActionStart:
			j, ok, _ := c.store.GetJob(act.JobID)
			if !ok || j.State != model.StateQueued {
				continue
			}
			if act.GrantedCores > 0 && act.GrantedCores < j.Needs.Cores {
				if j.AskedCores == 0 {
					j.AskedCores = j.Needs.Cores // asked again if it goes back to the queue
				}
				j.Needs.Cores = act.GrantedCores
			}
			if act.ClampMemMB > 0 {
				j.MemClampMB = act.ClampMemMB
				j.ClampNote = act.ClampNote
				fmt.Fprintf(os.Stderr, "takt: job %s clamped on %s: %s\n", j.ID, act.Machine, act.ClampNote)
			}
			j.HoldMemMB = act.HoldMemMB
			j.MemLimitMB = sched.NativeLimitMB(machineByName[act.Machine], j, max(act.HoldMemMB, act.GuessMemMB), memory.NativeLimitMB)
			j.State = model.StateRunning
			j.Starting, j.Permit = !j.Here, nil
			if j.LinkWait != "" {
				// Its machine is back (or another took it): no longer waiting.
				j.LinkWait, j.Reason = "", ""
			}
			j.Machine = act.Machine
			j.VM = sched.VMKind(machineByName[act.Machine], j)
			j.PlaceNote = act.Reason
			if act.Reason != "" {
				fmt.Fprintf(os.Stderr, "takt: job %s %s\n", j.ID, act.Reason)
			}
			j.StartedAt = now
			if why := c.startLocked(j); why != "" {
				c.held[j.ID] = why
				continue
			}
			toLaunch = append(toLaunch, struct {
				job model.Job
				m   model.Machine
			}{j, machineByName[act.Machine]})
		}
	}
	started := map[string]bool{}
	for _, l := range toLaunch {
		started[l.job.ID] = true
		running = append(running, l.job) // its machine is busy from this tick on
	}
	var unplaced []model.Job
	for _, j := range realQueued {
		if !started[j.ID] {
			unplaced = append(unplaced, j)
		}
	}
	c.noteStuckInsideLocked(slices.DeleteFunc(slices.Clone(placeable), func(j model.Job) bool { return started[j.ID] }), running)
	c.powerTickForLocked(machines, running, unplaced, history, now, wakeTargets)
	drained := c.removeDrainedLocked(machines, running)
	shed := c.shedForMemoryLocked(machines, running, now)
	c.mu.Unlock()

	for _, item := range toLaunch {
		go c.runJob(item.job, item.m)
	}
	for _, name := range drained {
		// As takt remove: its tunnel stays open a little, for its worker
		// to hear it was removed and uninstall itself.
		c.hub.Drop(name)
		c.RemoveTunnel(name, tunnelLinger)
	}
	for _, s := range shed {
		go c.requeue(s.job.ID, s.m, s.note, RequeueStopWait)
	}
}

type shedJob struct {
	job  model.Job
	m    model.Machine
	note string
}

// shedForMemoryLocked picks, on each Linux machine short of memory for
// what runs on it, one job to send back to the queue, so its jobs give the
// memory back before its sessions and apps are swapped out or killed: the
// lowest priority class first, and in it the newest. It sends one at a
// time per machine, sched.ShedCooldown apart, so each one's memory comes back
// before Takt judges again. The job keeps its id and reruns later or
// elsewhere, with no failure counted.
func (c *Coordinator) shedForMemoryLocked(machines []model.Machine, running []model.Job, now time.Time) []shedJob {
	var out []shedJob
	for _, m := range machines {
		why := sched.ShortOfMemory(m)
		if why == "" || now.Sub(c.shedAt[m.Name]) < sched.ShedCooldown {
			continue
		}
		j, ok := sched.ShedVictim(m.Name, running, c.requeueing)
		if !ok {
			continue
		}
		c.shedAt[m.Name] = now
		note := fmt.Sprintf("%s was short of memory (%s), so Takt sent this job back to the queue to free it", m.Name, why)
		fmt.Fprintf(os.Stderr, "takt: job %s: %s\n", j.ID, note)
		out = append(out, shedJob{job: j, m: m, note: note})
	}
	return out
}

// MinOwnMemMB is the least a clamped job's own container is capped at.
const MinOwnMemMB = 512

// startRun registers what stops this attempt of j, unless the attempt is
// already over: cancelled, or back in the queue, since it was launched.
func (c *Coordinator) startRun(j model.Job, cancel context.CancelFunc) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.isRunLocked(j.ID, j.Attempt()) {
		return false
	}
	c.cancels[j.ID] = cancel
	return true
}

// saveRun saves what a run changed on its copy of the job, while attempt is
// still the one running. Saving it regardless brought back a job cancelled
// meanwhile, which then ran to its end as if nobody had cancelled it.
func (c *Coordinator) saveRun(j model.Job, attempt int) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.isRunLocked(j.ID, attempt) {
		return false
	}
	_ = c.store.SaveJob(j) // the run goes on without it
	return true
}

func (c *Coordinator) isRunLocked(jobID string, attempt int) bool {
	if _, ended := c.unsaved[jobID]; ended {
		return false
	}
	cur, ok, _ := c.store.GetJob(jobID)
	return ok && cur.State == model.StateRunning && cur.Attempt() == attempt
}

// stopIfOver stops j on m when it was cancelled as it started there: the
// cancel's own stop may have come before the start. A job back in the queue
// is left to the reaper, since its next attempt may run on m already.
func (c *Coordinator) stopIfOver(j model.Job, m model.Machine) {
	if cur, ok, _ := c.store.GetJob(j.ID); ok && cur.State.Terminal() {
		c.stopOnWorker(m, j.ID)
	}
}

func (c *Coordinator) runJob(j model.Job, m model.Machine) {
	defer c.trackRun(j)()
	ctx, cancel := context.WithCancel(context.Background())
	if !c.startRun(j, cancel) {
		cancel()
		return // cancelled before it started
	}
	defer func() {
		cancel()
		c.mu.Lock()
		delete(c.cancels, j.ID)
		c.mu.Unlock()
	}()

	// A later attempt (an infra retry, or a run after its machine was
	// stopped) adds to the log: what ran before, and why it ran again,
	// stay readable. The attach offset counts only this attempt's output.
	logFlags := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	if j.Attempt() > 0 {
		logFlags = os.O_CREATE | os.O_WRONLY | os.O_APPEND
	}
	if err := os.WriteFile(attachOffsetPath(j.LogPath), []byte("0"), 0o600); err != nil {
		c.outputFailure(j, m, err)
		return
	}
	file, err := os.OpenFile(j.LogPath, logFlags, 0o600)
	if err != nil {
		c.outputFailure(j, m, err)
		return
	}
	defer file.Close()
	if j.Attempt() > 0 {
		_, _ = file.WriteString(joblog.PrepareEnd) // the last run may have been killed in its prepare step
	}
	logFile := joblog.Notes(file) // what is said here is Takt's, not the job's

	c.mu.Lock()
	var sealed string
	sm, kept := c.sealedSecrets[j.ID]
	if kept {
		sealed = sm[m.Name]
	}
	c.mu.Unlock()

	if len(j.SecretNames) > 0 && sealed == "" {
		msg := fmt.Sprintf("secret %s missing after coordinator restart; resubmit", strings.Join(j.SecretNames, ", "))
		if kept {
			// Its boxes are here, but none for this machine's key.
			msg = fmt.Sprintf("secret %s has no copy sealed for %s (only for %s); resubmit",
				strings.Join(j.SecretNames, ", "), m.Name, strings.Join(slices.Sorted(maps.Keys(sm)), ", "))
		}
		_, _ = fmt.Fprintln(logFile, "takt:", msg)
		c.finishJob(j.ID, model.StateLost, 1, 0, 0, 0, msg, "infra", m)
		return
	}

	history, _ := c.store.LoadHistoryStats()
	eff := sched.EffectiveNeeds(j, history)
	if from := sched.SizeOrigin(j, history); eff.MemMB != j.ReservedMemMB || eff.Cores != j.ReservedCores || from != j.SizedFrom {
		j.ReservedMemMB = eff.MemMB
		j.ReservedCores = eff.Cores
		j.SizedFrom = from
		if !c.saveRun(j, j.Attempt()) {
			return
		}
	}
	capCores := j.Needs.Cores
	if capCores <= 0 {
		capCores = eff.Cores
	}
	// capMem is the job container's own cap; its sidecars get the rest of
	// the reservation (eff.SidecarMemMB).
	ownMem := eff.MemMB - eff.SidecarMemMB
	capMem := j.Needs.MemMB
	if ownMem > capMem {
		capMem = ownMem
	}
	if j.MemClampMB > 0 && capMem+eff.SidecarMemMB > j.MemClampMB {
		capMem = j.MemClampMB - eff.SidecarMemMB
		if capMem < MinOwnMemMB {
			capMem = MinOwnMemMB
		}
	}
	if j.ClampNote != "" {
		_, _ = fmt.Fprintln(logFile, "takt: "+j.ClampNote)
	}
	if j.PlaceNote != "" {
		_, _ = fmt.Fprintln(logFile, "takt: "+j.PlaceNote)
	}
	memOrigin, memAsked := memCapOrigin(j, capMem, history)
	req := worker.ExecRequest{
		NativeMac:     sched.MacHostJob(m, j.Needs) && j.VM == "" && j.SnapshotRef != "" && j.Container == nil && j.Needs.Mac(),
		JobID:         j.ID,
		SentAt:        time.Now(),
		Attempt:       j.Attempt(),
		Command:       j.Command,
		WorkDir:       j.WorkDir,
		WorkSubdir:    j.WorkSubdir,
		Cores:         capCores,
		MemMB:         capMem,
		MemOrigin:     memOrigin,
		MemAskedMB:    memAsked,
		Features:      j.Needs.Features,
		SidecarMemMB:  sched.SidecarCapMB(j, history, eff.SidecarMemMB, capMem),
		Priority:      j.Priority,
		TimeoutSec:    j.TimeoutSec,
		Env:           append([]string(nil), j.Env...),
		SealedSecrets: sealed,
		RepoID:        j.RepoID,
		SnapshotRef:   j.SnapshotRef,
		BaseRef:       j.BaseRef,
		BaseBranch:    j.BaseBranch,
		With:          j.With,
		RepoPath:      j.RepoPath,
		PrepareCmd:    j.PrepareCmd,
		WindowsSetup:  j.WindowsSetup,
		WindowsEnv:    j.WindowsEnv,
		Project:       j.Project,
		Artifacts:     workerArtifactPatterns(j), // from the checkout's root, as the worker matches them
		Container:     j.Container,
		CanaryVersion: j.Canary,
		Owner:         c.id,
		HoldsSeat:     len(j.Seats) > 0,
		Interactive:   m.InteractiveMode(),
		ForwardPorts:  j.ForwardPorts,
	}
	if j.MemLimitMB > capMem {
		req.MemLimitMB = j.MemLimitMB
		req.MemKeepMB, req.MemSafetyMB = sched.KeepFreeMB(m)
		capMem = j.MemLimitMB
	}
	if err := c.addSeatLocks(&req, j, m); err != nil {
		c.handleInfraFailure(j, m, "find its seats' locks: "+err.Error(), 0)
		return
	}
	if j.RepoID != "" {
		req.RemoteGitURL = filepath.Join(c.stateDir, "repos", j.RepoID+".git")
	}
	if err := c.admitted(m, j); err != nil {
		c.notAdmitted(j, m, logFile, err)
		return
	}
	if j.Canary != "" {
		// The staged build runs this job; without it the job must fail, never
		// quietly run the live build.
		if err := c.fetchCanary(ctx, m, j.Canary, j.Labels); err != nil {
			if link.LinkFailed(err) {
				c.requeueForLink(j, m, logFile, err)
				return
			}
			_, _ = fmt.Fprintf(logFile, "takt: canary build %s on %s: %v\n", j.Canary, m.Name, err)
			// Retried like any infrastructure failure: a worker reconnecting
			// after an update can't take the download for a moment, and
			// that's no verdict on the build. Past the retries it fails;
			// it never runs the live build.
			c.handleInfraFailure(j, m, "canary build unavailable: "+err.Error(), 0)
			return
		}
		_, _ = fmt.Fprintf(logFile, "takt: canary: this job runs with takt %s\n", j.Canary)
	}

	if sched.InWindowsVM(m, j) && c.runWindowsVMJob(ctx, j, m, req, capMem, logFile, file.Close) {
		return // ran on a worker of its own in its VM; else the host's SSH runner takes it
	}

	if j.SnapshotRef != "" && j.RepoID != "" {
		shipStart := time.Now()
		if err := c.shipBundle(ctx, m, j); err != nil {
			if link.LinkFailed(err) {
				c.requeueForLink(j, m, logFile, err)
				return
			}
			c.handleInfraFailure(j, m, "ship git bundle: "+err.Error(), 0)
			return
		}
		j.ShipSec = time.Since(shipStart).Seconds()
		if !c.saveRun(j, j.Attempt()) {
			return
		}
		// The worker checks out from its mirror, which the bundle filled.
		req.RemoteGitURL = ""
	}
	if j.LinkRequeues > 0 {
		// Its start went out over a link that broke before the answer came
		// back; the request may have reached the worker and left a run there
		// (a dev server holding its port). Stop that one before this attempt
		// starts, rather than wait for the reaper to find it.
		c.stopAttemptOn(ctx, m, j)
	}
	if err := c.admitted(m, j); err != nil { // its files took a while
		c.notAdmitted(j, m, logFile, err)
		return
	}
	if !c.grantLaunch(&j, m, m.Name, false) {
		return
	}
	if err := c.sendStart(ctx, &j, m, m.Name, req); err != nil {
		if ctx.Err() != nil {
			c.stopIfOver(j, m) // the request may have reached the worker
		}
		if link.LinkFailed(err) {
			c.requeueForLink(j, m, logFile, err)
			return
		}
		c.handleInfraFailure(j, m, err.Error(), 0)
		return
	}
	c.launchTaken(&j)
	if len(j.Seats) > 0 {
		_ = c.store.SeatAcked(j.ID, j.Attempt())
	}
	_ = file.Close()
	c.attachAndFinish(j, m, 0, capMem)
}

// LinkReattachWait is how long a running job waits for its worker's link to
// come back (a network blip, a worker restarting to update) before it goes
// back to the queue to run elsewhere: a machine that went to sleep without
// saying so, or lost its network, may be away for hours.
var LinkReattachWait = 2 * time.Minute

// LinkStartRequeues caps how often, within LinkReattachWait, a job goes back
// to the queue because its machine's link failed as the job was starting.
var LinkStartRequeues = 3

// requeueForLink sends j back to the queue when the link to m failed as j
// was starting there (the worker restarting to update, a link that's going
// away): the job never started, so nothing it did failed. It keeps its id
// and its place in the queue, uses up no retry, and waits for m to
// reconnect, unless another machine can take it first. A start whose
// request reached the worker before the link broke may have left a run
// there; that attempt is no longer the job's, so the reaper stops it.
// Past LinkStartRequeues trips within LinkReattachWait, the job is lost.
func (c *Coordinator) requeueForLink(j model.Job, m model.Machine, logFile io.Writer, err error) {
	host := c.hostOf(m)
	cur, ok, _ := c.store.GetJob(j.ID)
	if !ok || cur.State != model.StateRunning || cur.Attempt() != j.Attempt() {
		return // cancelled, or already back in the queue
	}
	if c.isStopping() {
		return // the next coordinator starts it again
	}
	if ok, proof := c.mayRunAgain(&cur, LinkReattachWait); !ok {
		c.interrupt(cur, host, fmt.Sprintf("the link to %s failed as the job was starting (%v)", host.Name, err), proof, 0)
		return
	}
	now := time.Now()
	if cur.LinkFailedSince.IsZero() || now.Sub(cur.LinkFailedSince) > LinkReattachWait {
		cur.LinkFailedSince, cur.LinkRequeues = now, 0
	}
	if cur.LinkRequeues >= LinkStartRequeues {
		reason := fmt.Sprintf("infra failure: the link to %s failed %d times as the job was starting, so it never started (last: %v)", host.Name, cur.LinkRequeues+1, err)
		_, _ = fmt.Fprintln(logFile, "takt: "+reason)
		c.finishJob(j.ID, model.StateLost, 1, 0, 0, 0, reason, "infra", host)
		return
	}
	// Offline now, before the hub's own word of the drop lands, so the
	// scheduler doesn't send the job straight back to a link that's gone.
	if !c.hub.Connected(host.Name) {
		c.markOffline(host.Name)
	}
	_, _ = fmt.Fprintf(logFile, "takt: the link to %s failed as the job was starting (%v); it never started, and goes back to the queue until %s reconnects\n", host.Name, err, host.Name)
	backToQueue(&cur)
	cur.LinkRequeues++
	cur.LinkWait = host.Name
	cur.Reason = fmt.Sprintf("waits for %s to reconnect (its link failed as the job was starting: %v)", host.Name, err)
	if c.saveRun(cur, j.Attempt()) {
		c.triggerTick()
	}
}

// offlineRunWords says what a job still running on m, whose link dropped,
// waits for: "laptop went offline at 21:36; back to the queue at 21:38
// unless it reconnects" (attachAndFinish).
func offlineRunWords(m model.Machine, now time.Time) string {
	since := m.OfflineSince
	if since.IsZero() {
		since = now
	}
	back := since.Add(LinkReattachWait)
	if !back.After(now) {
		return fmt.Sprintf("%s went offline at %s; going back to the queue", m.Name, since.Local().Format("15:04"))
	}
	return fmt.Sprintf("%s went offline at %s; back to the queue at %s unless it reconnects", m.Name, since.Local().Format("15:04"), back.Local().Format("15:04"))
}

// waitLinked waits until a machine's link is up again, up to max.
func (c *Coordinator) waitLinked(ctx context.Context, name string, max time.Duration) bool {
	deadline := time.Now().Add(max)
	for time.Now().Before(deadline) {
		if c.hub.Connected(name) {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(time.Second):
		}
	}
	return false
}

func (c *Coordinator) attachAndFinish(j model.Job, m model.Machine, offset int64, capMem int) {
	defer c.trackRun(j)()
	var ctx context.Context
	var cancel context.CancelFunc
	if deadline := j.Deadline(); !deadline.IsZero() {
		if time.Now().After(deadline) {
			c.stopOnWorker(m, j.ID)
			c.finishJob(j.ID, model.StateFailed, 124, 0, 0, 0, fmt.Sprintf("timeout after %ds", j.TimeoutSec), "timeout", m)
			return
		}
		ctx, cancel = context.WithDeadline(context.Background(), deadline)
	} else {
		ctx, cancel = context.WithCancel(context.Background())
	}
	if !c.startRun(j, cancel) {
		cancel()
		c.stopIfOver(j, m)
		return
	}
	defer func() {
		cancel()
		c.mu.Lock()
		delete(c.cancels, j.ID)
		c.mu.Unlock()
	}()

	if j.Permit != nil {
		go c.watchStart(ctx, j, m)
	}

	file, err := os.OpenFile(j.LogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		c.outputFailure(j, m, err)
		return
	}
	defer file.Close()
	logFile := joblog.Notes(file)

	var res worker.ExecResult
	for {
		cw := &countingWriter{w: file, base: offset, log: j.LogPath}
		res = c.remoteFor(m).AttachJob(ctx, j.ID, j.Attempt(), offset, cw)
		dropped := strings.HasPrefix(res.InfraError, "link:")
		cw.end(dropped)
		if cw.err != nil {
			c.outputFailure(j, m, cw.err)
			return
		}
		offset += cw.n
		// A dropped link (the worker restarting to update, a network blip)
		// leaves the job running on the worker: attach again once the
		// worker is back, rather than run the job a second time elsewhere.
		if !dropped || ctx.Err() != nil || c.isStopping() {
			break
		}
		fmt.Fprintf(logFile, "\ntakt: the link to %s dropped (its worker may be restarting to update); the job keeps running there, and its output follows once it reconnects\n", c.hostOf(m).Name)
		if !c.waitLinked(ctx, m.Name, LinkReattachWait) {
			if ctx.Err() == nil && !c.isStopping() && !j.Here {
				// Its machine is gone: the job goes back to the queue, with
				// no failure or retry counted (nothing it did failed), and
				// the reaper stops its run there if the machine comes back.
				// A --here job is never run again by itself
				// (handleInfraFailure says why).
				host := c.hostOf(m)
				c.requeue(j.ID, host, host.Name+" went offline and didn't reconnect; back to the queue to run elsewhere", LidStopWait)
				return
			}
			break
		}
	}
	if c.isStopping() {
		// Leave StateRunning in SQLite so the next coordinator reattaches on startup.
		return
	}
	if ctx.Err() == context.DeadlineExceeded {
		c.stopOnWorker(m, j.ID)
		c.finishJob(j.ID, model.StateFailed, 124, 0, 0, 0, fmt.Sprintf("timeout after %ds", j.TimeoutSec), "timeout", m)
		return
	}
	c.completeJobExecution(ctx, j, m, res, capMem, logFile)
	c.letGo(j, m)
}

func (c *Coordinator) completeJobExecution(ctx context.Context, j model.Job, m model.Machine, res worker.ExecResult, capMem int, logFile io.Writer) {
	if c.isStopping() {
		return
	}
	// If cancelled, or sent back to the queue
	// (its machine was stopped), do not overwrite state.
	cur, ok, _ := c.store.GetJob(j.ID)
	if !ok || cur.State != model.StateRunning || cur.Attempt() != j.Attempt() {
		return
	}

	if res.InfraError != "" && res.OOMKills > 0 && capMem > 0 {
		// The kernel killed its processes at its cap before whatever else
		// went wrong (its runner lost too): a cap hit, never an infra failure.
		res.InfraError, res.ExitCode = "", 137
		res.FailReason = fmt.Sprintf("killed: memory cap %s reached", worker.FormatMemCap(capMem))
	}
	if res.MissingProgram != "" {
		c.programMissing(cur, m, res, logFile)
		return
	}
	if res.SeatLocked != nil {
		c.seatLockTaken(cur, m, *res.SeatLocked, logFile)
		return
	}
	if res.NoRoom != nil && (worker.IsLaunchVoid(res.InfraError) || !cur.RunsOnce() && !cur.Here) {
		c.noRoom(cur, m, res, logFile)
		return
	}
	if res.InfraError != "" {
		c.handleInfraFailure(cur, m, res.InfraError, res.PeakMemMB)
		return
	}
	if res.PrepareSec > 0 || res.CheckoutSec > 0 || res.RunSec > 0 || res.SidecarPeakMB > 0 || res.OOMKills != cur.OOMKills || res.RanContainers || res.ContainersCounted || res.PeakGPUMemMB != cur.PeakGPUMemMB {
		if latest, ok, _ := c.store.GetJob(j.ID); ok {
			latest.PeakGPUMemMB = res.PeakGPUMemMB
			latest.RanContainers = res.RanContainers
			latest.ContainersCounted = res.ContainersCounted
			latest.SidecarPeakMB = res.SidecarPeakMB
			latest.PrepareSec = res.PrepareSec
			latest.CheckoutSec = res.CheckoutSec
			latest.RunSec = res.RunSec
			latest.OOMKills = res.OOMKills
			c.saveRun(latest, j.Attempt())
		}
	}
	cur.OOMKills = res.OOMKills
	if res.ExitCode == 0 {
		_, artifacts, _ := c.bringBackArtifacts(ctx, m, j, logFile)
		defer os.Remove(artifacts)
		peak := res.PeakMemMB
		if res.OOMKills > 0 && capMem > peak {
			// It passed with processes killed at its cap: it needed the
			// cap and more, so its run teaches sizing that, and the next
			// one gets more.
			peak = capMem
		}
		c.finishJobSharing(j.ID, model.StateDone, 0, peak, res.AvgCPUCores, res.PeakCPUCores, "", "", m, artifacts)
		return
	}
	if worker.IsCapHit(res.FailReason) {
		c.handleMemoryCapOOM(cur, m, capMem, res.PeakMemMB, res.FailReason, logFile)
		return
	}
	failReason := res.FailReason
	if failReason == "" {
		failReason = fmt.Sprintf("exit %d", res.ExitCode)
	}
	artifacts, wanted, hints := c.failedRunArtifacts(ctx, m, j, logTail(j.LogPath, 64<<10), logFile)
	defer os.Remove(artifacts)
	if len(hints) > 0 || len(wanted) > len(j.Artifacts) {
		if latest, ok, _ := c.store.GetJob(j.ID); ok {
			latest.FailHints = hints
			if len(wanted) > len(latest.Artifacts) {
				latest.Artifacts = wanted // so its client fetches the screenshots too
			}
			c.saveRun(latest, j.Attempt())
		}
	}
	c.finishJobSharing(j.ID, model.StateFailed, res.ExitCode, res.PeakMemMB, res.AvgCPUCores, res.PeakCPUCores, failReason, "", m, artifacts)
}

// handleMemoryCapOOM ends a run stopped at its memory cap: it goes back to
// the queue once with 1.5x the memory, else it is lost. Either way its log
// gets one line that says so, and nothing calls it an infra failure.
func (c *Coordinator) handleMemoryCapOOM(j model.Job, m model.Machine, capMemMB, peakMemMB int, reason string, logFile io.Writer) {
	m = c.hostOf(m) // history, sizing and failures count against the physical machine
	now := time.Now()
	dur := now.Sub(j.StartedAt).Seconds()
	observed := peakMemMB
	if j.MemLimitMB > 0 && peakMemMB > 0 {
		// Stopped for the machine's sake, short of its own limit: what it
		// used is what it needed more than.
		capMemMB = min(capMemMB, peakMemMB)
	}
	if capMemMB > observed {
		observed = capMemMB
	}
	// Record the observed peak as an OOM so learned sizing immediately raises above it.
	_ = c.store.RecordRun(store.Run{Project: j.Project, Kind: j.Kind, Family: j.Family, Machine: m.Name, DurationSec: dur, PeakMemMB: observed, Outcome: "oom", At: now})

	// Compute 1.5x cap (rounded up to 512 MB), bounded by what some online
	// machine can actually give the job: the placement filter's own answer,
	// with interactive use's share, Docker's or a VM's size and the job's
	// needs (a browser, a GPU) counted. Bounding by a machine's total memory
	// let a retry ask for more than any machine would place, and it waited
	// in the queue forever.
	bumped := sched.CapKillStep(observed)
	machines, _ := c.store.ListMachines()
	bumped = c.largestPlaceable(machines, j, bumped, capMemMB, now)

	stopped := worker.CapStopped(reason)
	if ok, proof := c.mayRunAgain(&j, 0); !ok {
		c.interrupt(j, m, stopped, proof, observed)
		return
	}
	say := func(line string) {
		if logFile != nil {
			_, _ = fmt.Fprintf(logFile, "\ntakt: %s\n", line)
		}
	}
	if attempt := j.Attempt(); j.Retries == 0 && bumped > capMemMB {
		j.Retries++
		j.Needs.MemMB = bumped
		j.MemClampMB, j.ClampNote = 0, "" // judged again against the bigger ask
		j.HoldMemMB, j.MemLimitMB = 0, 0
		j.State = model.StateQueued
		j.Machine, j.VM, j.PlaceNote = "", "", ""
		j.PeakMemMB = observed
		j.WasteCause = "infra"
		j.Reason = fmt.Sprintf("retrying with %s after it was %s", worker.FormatMemCap(bumped), stopped)
		say(fmt.Sprintf("%s; retrying with %s", stopped, worker.FormatMemCap(bumped)))
		if c.saveRun(j, attempt) {
			c.triggerTick()
		}
		return
	}
	switch {
	case j.Retries > 0:
		stopped += "; it was retried once already, so ask for more with --mem"
	default:
		stopped += "; no machine has more memory to retry it with"
	}
	say(stopped)
	c.finishJob(j.ID, model.StateLost, 137, observed, 0, 0, stopped, "infra", m)
}

func (c *Coordinator) handleInfraFailure(j model.Job, m model.Machine, reason string, peakMemMB int) {
	m = c.hostOf(m) // history, sizing and failures count against the physical machine
	if cur, ok, _ := c.store.GetJob(j.ID); !ok || cur.State != model.StateRunning || cur.Attempt() != j.Attempt() {
		// Cancelled, or back in the queue because its machine was stopped:
		// this run ending is no failure, and uses up no retry.
		return
	}
	// It ran in the per-user install this machine moved from (worker/movedjobs.go).
	if strings.HasPrefix(reason, worker.MovedLeft) {
		c.finishJob(j.ID, model.StateLost, 1, peakMemMB, 0, 0, reason, "", m)
		return
	}
	if ok, proof := c.mayRunAgain(&j, 0); !ok {
		c.interrupt(j, m, "infra failure: "+reason, proof, peakMemMB)
		return
	}
	// A run-once job proven not to have started goes back to the queue: the
	// coordinator took its attempt back, or stopped before sending it.
	unstarted, attempt := worker.IsLaunchVoid(reason), j.Attempt()
	if j.RunsOnce() && reason == worker.RunnerGone && j.Retries < 1 {
		unstarted = true
		j.Retries++
	}
	if unstarted || strings.HasPrefix(reason, worker.MovedRequeue) {
		backToQueue(&j) // a new attempt, with no failure or retry counted
		j.Reason = reason
		if c.saveRun(j, attempt) {
			c.triggerTick()
		}
		return
	}
	now := time.Now()
	dur := now.Sub(j.StartedAt).Seconds()
	_ = c.store.RecordRun(store.Run{Project: j.Project, Kind: j.Kind, Family: j.Family, Machine: m.Name, DurationSec: dur, PeakMemMB: peakMemMB, Outcome: "infra", At: now})

	// A --here job runs in its person's folder as it is, and what it did
	// there (files written, containers started, a deploy, a benchmark's
	// finished attempts) isn't undone: run again from the start under the
	// same id, it repeated all of it unasked. It ends here, and says why.
	if j.Here {
		why := hereNotRerun(m.Name, reason)
		appendJobLog(j.LogPath, why)
		c.finishJob(j.ID, model.StateLost, 1, peakMemMB, 0, 0, why, "infra", m)
		return
	}

	if j.Retries < 1 {
		j.TriedMachines = append(j.TriedMachines, m.Name)
		j.TriedAt = now
		// Only requeue for retry elsewhere if another online machine can statically fit this job.
		if c.fitsSomewhere(j, now) {
			j.Retries++
			j.State = model.StateQueued
			j.Machine, j.VM, j.PlaceNote = "", "", ""
			j.Reason = "retrying elsewhere after infra failure: " + reason
			if c.saveRun(j, attempt) {
				c.triggerTick()
			}
			return
		}
	}
	c.finishJob(j.ID, model.StateLost, 1, peakMemMB, 0, 0, "infra failure: "+reason, "infra", m)
}

func (c *Coordinator) finishJob(jobID string, state model.JobState, exitCode, peakMemMB int, avgCores, peakCores float64, reason, wasteCause string, m model.Machine) {
	c.finishJobSharing(jobID, state, exitCode, peakMemMB, avgCores, peakCores, reason, wasteCause, m, "")
}

// finishJobSharing is finishJob for a run whose artifacts (a gzipped tar's
// file, "" for none) the jobs attached to it get as well.
func (c *Coordinator) finishJobSharing(jobID string, state model.JobState, exitCode, peakMemMB int, avgCores, peakCores float64, reason, wasteCause string, m model.Machine, artifacts string) {
	m = c.hostOf(m) // history, sizing and failures count against the physical machine
	now := time.Now()
	c.mu.Lock()
	j, ok, _ := c.store.GetJob(jobID)
	if _, ended := c.unsaved[jobID]; ended || !ok || j.State != model.StateRunning {
		// Already over, or back in the queue (its machine was stopped):
		// the run that ended here no longer decides how the job ends.
		c.mu.Unlock()
		return
	}
	j.State = state
	j.Starting = false
	j.ExitCode = exitCode
	j.PeakMemMB = peakMemMB
	j.AvgCPUCores = avgCores
	j.PeakCPUCores = peakCores
	j.Reason = reason
	j.WasteCause = wasteCause
	j.EndedAt = now

	dur := now.Sub(j.StartedAt).Seconds()
	// A run whose work was in containers it started measured only their
	// client, unless they ran in a slice of its own: it keeps its
	// duration, but sizes nothing.
	unmeasured := j.RanContainers && !j.ContainersCounted
	sizedMem, sizedAvg, sizedPeak := peakMemMB, avgCores, peakCores
	if unmeasured {
		sizedMem, sizedAvg, sizedPeak = 0, 0, 0
	}
	if state == model.StateDone {
		_ = c.store.RecordRun(store.Run{Project: j.Project, Kind: j.Kind, Family: j.Family, Machine: m.Name, DurationSec: dur, PeakMemMB: sizedMem, PeakGPUMemMB: j.PeakGPUMemMB, SidecarPeakMB: j.SidecarPeakMB, AvgCores: sizedAvg, PeakCores: sizedPeak, Outcome: "done", At: now})
		if hist, err := c.store.LoadHistoryStats(); err == nil && !unmeasured {
			j.SizingHint = sched.OverAskHint(j, hist)
		}
	} else if state == model.StateFailed {
		_ = c.store.RecordRun(store.Run{Project: j.Project, Kind: j.Kind, Family: j.Family, Machine: m.Name, DurationSec: dur, PeakMemMB: sizedMem, PeakGPUMemMB: j.PeakGPUMemMB, SidecarPeakMB: j.SidecarPeakMB, AvgCores: sizedAvg, PeakCores: sizedPeak, Outcome: "failed", At: now})
		active, _ := c.store.ListJobsByStates(model.StateQueued, model.StateRunning)
		for _, act := range sched.GroupFailFast(j, active) {
			c.cancelLocked(act.JobID, act.Reason, "fail_fast")
		}
	}
	j = c.saveEndLocked(j)

	// The jobs attached to this one end as it did, with its artifacts. They
	// are read from the store, so a job attached before a coordinator
	// restart, or while this one's artifacts came back, still ends with it.
	var attachedFinished []model.Job
	for _, aj := range c.attachedToLocked(jobID) {
		aj.State = j.State
		aj.ExitCode = j.ExitCode
		aj.PeakMemMB = peakMemMB
		aj.PeakGPUMemMB = j.PeakGPUMemMB
		aj.Machine, aj.VM = j.Machine, j.VM
		if j.Reason != "" {
			aj.Reason = j.Reason + " (in job " + j.ID + ", whose run it shared)"
		}
		// It ran as the job it attached to: without that job's start,
		// its duration came out as the time since year 1.
		aj.StartedAt = j.StartedAt
		aj.EndedAt = now
		aj = c.saveEndLocked(aj)
		attachedFinished = append(attachedFinished, aj)
	}
	c.mu.Unlock()

	// Each attached job's artifacts are its own copy, in place before its
	// waiters hear it ended: its client writes them into its own checkout.
	for _, aj := range attachedFinished {
		if err := c.shareArtifacts(aj, artifacts); err != nil {
			fmt.Fprintf(os.Stderr, "takt: artifacts of %s for attached job %s: %v\n", jobID, aj.ID, err)
		}
	}
	c.notifyWaiters(j)
	for _, aj := range attachedFinished {
		c.notifyWaiters(aj)
	}
	c.triggerTick()
}

func (c *Coordinator) Cancel(jobID, reason string) error {
	c.mu.Lock()
	err := c.cancelLocked(jobID, reason, "cancelled")
	c.mu.Unlock()
	c.triggerTick()
	return err
}

func (c *Coordinator) cancelLocked(jobID, reason, wasteCause string) error {
	j, ok, err := c.store.GetJob(jobID)
	if err != nil || !ok {
		return fmt.Errorf("job %s not found", jobID)
	}
	if j.State.Terminal() {
		return nil
	}
	return c.cancelJobLocked(j, reason, wasteCause)
}

func (c *Coordinator) cancelJobLocked(j model.Job, reason, wasteCause string) error {
	jobID := j.ID
	j.State = model.StateCancelled
	j.Starting = false
	j.Reason = reason
	j.WasteCause = wasteCause
	j.EndedAt = time.Now()
	if j.Withdrawn {
		if err := c.store.SaveJobDurably(j); err != nil { // before anyone is told
			return err
		}
	} else {
		_ = c.store.SaveJob(j)
	}
	if cancel, ok := c.cancels[jobID]; ok {
		cancel()
		delete(c.cancels, jobID)
	}
	if j.Machine != "" && j.AttachedTo == "" { // an attached job runs nothing of its own
		if m, mok, _ := c.store.GetMachine(j.Machine); mok {
			appendJobLog(j.LogPath, stoppingLine(reason))
			c.holdRoomLocked(j) // until the worker says it is gone (ending.go)
			go c.stopOnWorker(m, jobID)
		}
	}
	if wasteCause == "infra" {
		c.endAttachedLocked(j) // out of time: the run would end theirs too
	} else {
		c.releaseAttachedLocked(j) // the jobs attached to it still get a run
	}
	go c.notifyWaiters(j)
	return nil
}

// Wait blocks until jobID reaches a terminal state.
func (c *Coordinator) Wait(ctx context.Context, jobID string) (model.Job, error) {
	c.mu.Lock()
	j, ok, err := c.callerJobLocked(jobID)
	if err != nil || !ok {
		c.mu.Unlock()
		return model.Job{}, fmt.Errorf("job %s not found", jobID)
	}
	if j.State.Terminal() {
		c.mu.Unlock()
		return j, nil
	}
	ch := make(chan model.Job, 1)
	c.waiters[jobID] = append(c.waiters[jobID], ch)
	delete(c.alone, jobID)
	c.mu.Unlock()

	select {
	case done := <-ch:
		return done, nil
	case <-ctx.Done():
		c.mu.Lock()
		ws := c.waiters[jobID]
		for i, w := range ws {
			if w == ch {
				ws = append(ws[:i:i], ws[i+1:]...)
				break
			}
		}
		if len(ws) == 0 {
			delete(c.waiters, jobID)
		} else {
			c.waiters[jobID] = ws
		}
		c.mu.Unlock()
		return model.Job{}, ctx.Err()
	}
}

func (c *Coordinator) notifyWaiters(j model.Job) {
	c.mu.Lock()
	c.notifyWaitersLocked(j)
	c.mu.Unlock()
}

func (c *Coordinator) notifyWaitersLocked(j model.Job) {
	chans := c.waiters[j.ID]
	delete(c.waiters, j.ID)
	if j.State.Terminal() {
		c.dropSealedLocked(j.ID)
	}
	for _, ch := range chans {
		select {
		case ch <- j:
		default:
		}
	}
}

// AddMachine puts a machine straight into the store, as if it had joined:
// tests (this package's and others') build fleets with it.
func (c *Coordinator) AddMachine(m model.Machine) error {
	if err := c.store.UpsertMachine(m); err != nil {
		return err
	}
	c.triggerTick()
	return nil
}

// Status builds a full coordinator status summary.
func (c *Coordinator) Status() (model.StatusSummary, error) {
	machines, err := c.store.ListMachines()
	if err != nil {
		return model.StatusSummary{}, err
	}
	running, _ := c.store.ListJobsByStates(model.StateRunning)
	queued, _ := c.store.ListJobsByStates(model.StateQueued)
	recent, _ := c.store.ListRecentJobs(50)
	history, _ := c.store.LoadHistoryStats()
	p50, p90, waste, dedupeHits, _ := c.store.ComputeMetrics(time.Now().Add(-24 * time.Hour))

	c.mu.Lock()
	if len(c.unsaved) > 0 {
		for _, j := range c.unsaved {
			recent = append(recent, j)
		}
		running = slices.DeleteFunc(running, func(j model.Job) bool { _, ended := c.unsaved[j.ID]; return ended })
		queued = slices.DeleteFunc(queued, func(j model.Job) bool { _, ended := c.unsaved[j.ID]; return ended })
	}
	c.sealedForLocked(queued) // their wait reasons name machines without their secrets
	draining := c.draining
	borrows, stuckInside := maps.Clone(c.borrows), maps.Clone(c.stuckInside)
	held := make(map[string]string, len(c.held))
	for k, v := range c.held {
		held[k] = v
	}
	telLatest := make(map[string]*model.MachineTelemetry, len(c.telemetryLatest))
	for k, v := range c.telemetryLatest {
		cp := *v
		telLatest[k] = &cp
	}
	telHist := make(map[string][]model.TelemetryPoint, len(c.telemetryHist))
	for k, v := range c.telemetryHist {
		cp := make([]model.TelemetryPoint, len(v))
		copy(cp, v)
		telHist[k] = cp
	}
	c.mu.Unlock()

	now := time.Now()
	promise(c.memoryPolicy(), queued, history)
	usageByMachine := sched.UsageOf(machines, running, history, now)
	ms := make([]model.MachineStatus, 0, len(machines))
	for _, m := range machines {
		if m.EphemeralJob != "" {
			continue // a Windows job's own VM: its host shows the job
		}
		if t, ok := telLatest[m.Name]; ok {
			m.Telemetry = t
		}
		if h, ok := telHist[m.Name]; ok {
			m.History = h
		}
		item := model.MachineStatus{Machine: m}
		if !m.Online {
			item.Upgrade = ""
		}
		if until, ok := c.upgrading.Load(m.Name); ok {
			if now.Before(until.(time.Time)) {
				item.Upgrade = "Upgrading…"
			} else {
				c.upgrading.CompareAndDelete(m.Name, until)
			}
		}
		item.State = m.MachineState()
		item.Runs = m.Capabilities()
		item.InteractiveOn, item.InteractiveCores, item.InteractiveMemMB = m.InteractiveMode(), sched.InteractiveCores(m), sched.InteractiveMem(m)
		item.KeepCores, item.KeepMemMB, item.SleepAfterSec = sched.KeepCores(m), sched.KeepMemMB(m), int(m.SleepsAfter()/time.Second)
		if !m.Coordinator && !m.CommandPower {
			item.SleepWhyNot = m.Power.WhyNot()
		}
		u := usageByMachine[m.Name]
		if m.Online {
			item.VRAM = sched.GPUCapacity(m, u)
		}
		item.RunningJobs, item.ReservedCores, item.ReservedMemMB = u.Jobs, u.Cores, u.MemMB
		if t, ok := c.TunnelFor(m.Name); ok {
			from := c.selfName()
			if from == "" {
				from = "the coordinator's machine"
			}
			detail := "reached through an SSH tunnel from " + from + " (" + t.Host + ")"
			if !c.TunnelUp(m.Name) {
				detail += ", reconnecting"
			}
			item.Readiness = append(append([]model.ReadyItem(nil), item.Readiness...), model.ReadyItem{What: "SSH tunnel", Detail: detail, Info: true})
		}
		ms = append(ms, item)
	}
	order := c.machineOrder(machines)
	model.SortMachines(ms, func(m model.MachineStatus) model.Machine { return m.Machine }, order)
	for i := range queued {
		if queued[i].AttachedTo != "" {
			// It waits for the job it shares, not for room of its own.
			queued[i].WaitReason, queued[i].WaitShort = queued[i].Reason, "Shares the run of job "+queued[i].AttachedTo
			continue
		}
		waits := queued[i]
		if b := borrows[waits.ID]; b.machine != "" {
			waits = b.pin(waits)
		}
		w := waitWordsFor(waits, ms, usageByMachine, held[queued[i].ID], history, draining, now)
		queued[i].WaitReason, queued[i].WaitRoom, queued[i].WaitShort = w.why, w.room, w.short
		queued[i].WaitsOn, queued[i].WaitNeedsPerson = w.wontWake, w.person || stuckInside[queued[i].ID]
		// What it will reserve, which a learned size can make more or
		// less than it asked: the queue shows this, beside its reason.
		queued[i].ReservedMemMB, queued[i].ReservedCores = w.n.MemMB, w.n.Cores
	}
	for i, r := range running {
		if r.VM == "" {
			// Started before jobs recorded their VM: its machine says.
			for _, m := range machines {
				if m.Name == r.Machine {
					running[i].VM = sched.VMKind(m, r)
				}
			}
		}
		for _, m := range machines {
			if m.Name == r.Machine && !m.Online && r.AttachedTo == "" {
				running[i].WaitReason = offlineRunWords(m, now)
			}
		}
	}
	events, _ := c.store.ListEvents(50)
	if events == nil {
		events = []model.Event{}
	}
	return model.StatusSummary{
		CoordinatorVersion: model.BuildVersion,
		PanelActions:       true,
		Draining:           draining,
		AgentsTaught:       agentsTaught(),
		CoordinatorGitFix:  coordinatorGitFix(),
		Machines:           ms,
		Order:              order,
		Running:            running,
		Queued:             queued,
		Uploads:            c.Uploads(),
		Recent:             recent,
		MedianSubmitSec:    p50,
		P90SubmitSec:       p90,
		WasteHours:         waste,
		DedupeHits:         dedupeHits,
		Events:             events,
		Pairs:              pairsForStatus(c.PendingPairs()),
	}, nil
}

// ServeUnix starts the coordinator HTTP/JSON API on a Unix domain socket.
func (c *Coordinator) ServeUnix(ctx context.Context) error {
	systemWindows := false
	sock := SocketPath(c.stateDir)
	_ = os.Remove(sock)
	_ = os.MkdirAll(filepath.Dir(sock), 0o700)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		return err
	}
	if sys, ok := paths.SystemInstall(); ok && runtime.GOOS == "windows" && filepath.Clean(c.stateDir) == filepath.Clean(sys.State) {
		// The Windows socket does not provide a verified admin UID.
		systemWindows = true
		// Windows: the run folder's ACL, which the installer sets, says who
		// gets in (peer.go's check is for Unix).
	} else if ok && filepath.Clean(c.stateDir) == filepath.Clean(sys.State) {
		// A system install: the people who use this machine reach it too,
		// each let in by who they are (peer.go).
		_ = os.Chmod(sock, 0o666)
		ln = &peerListener{Listener: ln, check: newPeerCheck(sys), logf: func(f string, a ...any) { fmt.Fprintf(os.Stderr, f+"\n", a...) }}
	} else {
		_ = os.Chmod(sock, 0o600)
	}

	c.StartLoops()
	srv := &http.Server{Handler: c.routes()}
	if _, shared := ln.(*peerListener); shared || systemWindows {
		srv.ConnContext = powerPeer
	}
	go func() {
		<-ctx.Done()
		c.mu.Lock()
		c.stopping = true
		c.mu.Unlock()
		// net.UnixListener unlinks on close. Serve may return before
		// Close does, and a successor can already own this path.
		_ = srv.Close()
	}()
	err = srv.Serve(ln)
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}

// routes is the client API on the coordinator's own Unix socket: all of it.
func (c *Coordinator) routes() http.Handler {
	mux := http.NewServeMux()
	c.addRoutes(mux, false)
	return mux
}

// addRoutes registers the client API. Every joined machine administers
// the fleet over the network (remote) as the coordinator's machine does:
// settings, join lines, approvals, removing a machine, drain. Its token
// already runs jobs on every machine, so these add no power. The exception
// is a machine that isn't trusted, the one trusted less: it changes only
// its own settings, and never whether it is trusted. What works through the
// coordinator's own machine (SSH tunnels, its power commands, its own
// worker) stays there.
func (c *Coordinator) addRoutes(mux *http.ServeMux, remote bool) {
	c.addWindowsRoutes(mux)
	withVersion := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Takt-Version", model.BuildVersion)
			h(w, r)
		}
	}
	local := func(h http.HandlerFunc) http.HandlerFunc {
		if !remote {
			return h
		}
		return func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "this runs on the coordinator's machine only", http.StatusForbidden)
		}
	}
	admin := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if from := clientMachine(r); c.submitOff(from) {
				http.Error(w, fmt.Sprintf("%s can't change the fleet: it isn't trusted. %s", from, submitFix(from)), http.StatusForbidden)
				return
			}
			h(w, r)
		}
	}

	c.addFleetRoutes(mux, withVersion, admin)
	mux.HandleFunc("GET /status", withVersion(func(w http.ResponseWriter, r *http.Request) {
		st, err := c.Status()
		st.Admin = !c.submitOff(clientMachine(r))
		c.hideUnknown(&st, clientMachine(r))
		writeJSON(w, st, err)
	}))
	mux.HandleFunc("GET /machines", withVersion(func(w http.ResponseWriter, r *http.Request) {
		ms, err := c.store.ListMachines()
		for i := range ms {
			ms[i].State = ms[i].MachineState()
		}
		model.SortMachines(ms, func(m model.Machine) model.Machine { return m }, c.machineOrder(ms))
		writeJSON(w, ms, err)
	}))
	mux.HandleFunc("GET /alive", withVersion(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent) // for a client that waits (Client.Attend)
	}))
	mux.HandleFunc("GET /capabilities", withVersion(func(w http.ResponseWriter, r *http.Request) {
		caps, err := c.Capabilities()
		writeJSON(w, caps, err)
	}))
	// Stop using, use again, auto-sleep, what it runs and check again: from the
	// coordinator's machine and from any joined machine, for any machine.
	// A joined machine already sends jobs to the others and sleeps and wakes
	// them, so their settings add no power. One that isn't trusted is the
	// machine trusted less: it changes only itself.
	mayChange := func(w http.ResponseWriter, r *http.Request, name string) bool {
		from := clientMachine(r)
		if from == "" {
			return true
		}
		if target, err := c.resolveMachine(name); err == nil && target.Name != from && c.submitOff(from) {
			http.Error(w, fmt.Sprintf("%s can change only its own settings (it isn't trusted), and %s is another machine. %s", from, target.Name, submitFix(from)), http.StatusForbidden)
			return false
		}
		return true
	}
	pause := func(on bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			var in struct {
				Machine string `json:"machine"`
			}
			if r.ContentLength != 0 {
				if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil {
					http.Error(w, err.Error(), 400)
					return
				}
			}
			from := clientMachine(r)
			name := in.Machine
			if name == "" {
				name = from
			}
			if name == "" {
				http.Error(w, "name the machine (takt machine set <machine> --jobs off)", 400)
				return
			}
			if !mayChange(w, r, name) {
				return
			}
			res, err := c.StopUsing(name, on)
			writeJSON(w, res, err)
		}
	}
	mux.HandleFunc("POST /pause", withVersion(pause(true)))
	mux.HandleFunc("POST /resume", withVersion(pause(false)))
	mux.HandleFunc("POST /machines/{name}/check", withVersion(func(w http.ResponseWriter, r *http.Request) {
		if !mayChange(w, r, r.PathValue("name")) {
			return
		}
		ms, err := c.CheckAgain(r.PathValue("name"))
		writeJSON(w, ms, err)
	}))
	mux.HandleFunc("POST /join-command", withVersion(admin(func(w http.ResponseWriter, r *http.Request) {
		var opts JoinOptions
		if r.ContentLength != 0 {
			if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&opts); err != nil && !errors.Is(err, io.EOF) {
				http.Error(w, err.Error(), 400)
				return
			}
		}
		lines, err := c.JoinCommand(opts)
		// not_used and host echo what the line does, so a client can tell
		// a coordinator from before them, which ignores both.
		writeJSON(w, map[string]any{"line": lines.Sh, "windows_line": lines.PowerShell, "installed_line": lines.Installed, "installed_root_line": lines.InstalledRoot, "hosts": joinHosts(opts), "not_used": opts.NotUsed, "host": opts.Host, "name": opts.Name, "replace": opts.Replace}, err)
	})))
	// Machines asking to join through the installer: list them, and approve
	// or deny one by its code (takt approve, takt deny).
	mux.HandleFunc("POST /panel-action", withVersion(admin(c.panelAction)))
	mux.HandleFunc("GET /pairs", withVersion(admin(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, c.PendingPairs(), nil)
	})))
	mux.HandleFunc("POST /pairs/{code}/{decision}", withVersion(admin(func(w http.ResponseWriter, r *http.Request) {
		d := r.PathValue("decision")
		if d != "approve" && d != "deny" {
			http.NotFound(w, r)
			return
		}
		out, err := c.DecidePair(r.PathValue("code"), d == "approve")
		writeJSON(w, out, err)
	})))
	// Reverse SSH tunnels (takt join --tunnel): the key they log in with,
	// adding one, and whether one is connected.
	mux.HandleFunc("GET /tunnel-key", withVersion(local(func(w http.ResponseWriter, r *http.Request) {
		key, err := c.TunnelKey()
		writeJSON(w, map[string]string{"key": key}, err)
	})))
	mux.HandleFunc("POST /tunnels", withVersion(local(func(w http.ResponseWriter, r *http.Request) {
		var t Tunnel
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&t); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		writeJSON(w, map[string]bool{"ok": true}, c.AddTunnel(t))
	})))
	mux.HandleFunc("GET /tunnels/{machine}", withVersion(local(func(w http.ResponseWriter, r *http.Request) {
		_, ok := c.TunnelFor(r.PathValue("machine"))
		writeJSON(w, map[string]bool{"recorded": ok, "up": c.TunnelUp(r.PathValue("machine"))}, nil)
	})))
	mux.HandleFunc("POST /join-code", withVersion(admin(func(w http.ResponseWriter, r *http.Request) {
		var opts JoinOptions
		if r.ContentLength != 0 {
			_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&opts)
		}
		code, err := c.JoinCode(opts)
		writeJSON(w, map[string]string{"code": code}, err)
	})))
	mux.HandleFunc("POST /join-self", withVersion(local(func(w http.ResponseWriter, r *http.Request) {
		cfg, err := c.joinSelf(r.URL.Query().Get("name"))
		writeJSON(w, cfg, err)
	})))
	mux.HandleFunc("POST /machines/{name}/power-commands", withVersion(local(c.configurePower)))
	mux.HandleFunc("POST /machines/{name}/drain", withVersion(func(w http.ResponseWriter, r *http.Request) {
		if !mayChange(w, r, r.PathValue("name")) {
			return
		}
		var in struct {
			Cancel bool `json:"cancel"`
			Remove bool `json:"remove"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		res, err := c.DrainMachine(r.PathValue("name"), !in.Cancel, in.Remove)
		writeJSON(w, res, err)
	}))
	mux.HandleFunc("POST /machines/{name}/sleep", withVersion(func(w http.ResponseWriter, r *http.Request) {
		if forbidden(w, c.refuseOtherMachine(clientMachine(r), r.PathValue("name"), "sleep")) {
			return
		}
		err := c.Sleep(r.PathValue("name"))
		writeJSON(w, map[string]string{"asleep": r.PathValue("name")}, err)
	}))
	mux.HandleFunc("POST /machines/{name}/wake", withVersion(func(w http.ResponseWriter, r *http.Request) {
		if forbidden(w, c.refuseOtherMachine(clientMachine(r), r.PathValue("name"), "wake")) {
			return
		}
		took, err := c.Wake(r.Context(), r.PathValue("name"))
		writeJSON(w, map[string]any{"awake": r.PathValue("name"), "took_sec": took.Seconds()}, err)
	}))
	mux.HandleFunc("POST /machines/{name}/settings", withVersion(func(w http.ResponseWriter, r *http.Request) {
		if !mayChange(w, r, r.PathValue("name")) {
			return
		}
		var in struct {
			AutoSleep   *bool `json:"auto_sleep"`
			Interactive *bool `json:"interactive"`
			WindowsVMs  *bool `json:"windows_vms"`
			MacNative   *bool `json:"macos_native"`
			MacOSVMs    *bool `json:"macos_vms"`
			LinuxVM     *bool `json:"linux_vm"`
			// The values beside the switches; 0 is Takt's own again.
			AutoSleepAfterSec    *int `json:"auto_sleep_after_sec"`
			InteractiveKeepCores *int `json:"interactive_keep_cores"`
			InteractiveKeepMemMB *int `json:"interactive_keep_mem_mb"`
			// Submit: whether commands on it may send jobs to other
			// machines. Never from a machine that has it off.
			Submit *bool `json:"submit"`
			// AcceptLabels: the labels of the jobs it takes, none for every
			// job. Never from a machine that isn't trusted, itself included.
			AcceptLabels *[]string `json:"accept_labels"`
			// SeatLocks changes the lock folders of seats there, each as
			// seat=folder, and seat= for none.
			SeatLocks []string `json:"seat_locks"`
			// MCP names the agent session that asks, for the log line.
			MCP string `json:"mcp"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		if in.MacNative != nil && in.MacOSVMs != nil {
			http.Error(w, "choose one macOS execution mode", http.StatusBadRequest)
			return
		}
		if asker := clientMachine(r); in.Submit != nil && c.submitOff(asker) {
			http.Error(w, fmt.Sprintf("%s can't make itself trusted. %s", asker, submitFix(asker)), http.StatusForbidden)
			return
		}
		if asker := clientMachine(r); in.AcceptLabels != nil && c.submitOff(asker) {
			http.Error(w, fmt.Sprintf("%s can't change which jobs a machine accepts: it isn't trusted. %s", asker, submitFix(asker)), http.StatusForbidden)
			return
		}
		from := "the CLI or MCP"
		if in.MCP != "" {
			from = "MCP (" + sessionLabel(in.MCP) + ")"
		}
		if asker := clientMachine(r); asker != "" {
			from += " on " + asker
		}
		var err error
		answer := map[string]any{"machine": r.PathValue("name")}
		if in.AutoSleep != nil {
			err = c.SetAutoSleep(r.PathValue("name"), *in.AutoSleep, from)
		}
		if in.Interactive != nil && err == nil {
			answer["interactive_said"], err = c.SetInteractive(r.PathValue("name"), *in.Interactive, from)
		}
		if in.Submit != nil && err == nil {
			err = c.SetSubmit(r.PathValue("name"), *in.Submit, from)
		}
		if in.AcceptLabels != nil && err == nil {
			err = c.SetAcceptLabels(r.PathValue("name"), *in.AcceptLabels, from)
		}
		if len(in.SeatLocks) > 0 && err == nil {
			err = c.SetSeatLocks(r.PathValue("name"), in.SeatLocks, from)
		}
		if in.AutoSleepAfterSec != nil && err == nil {
			err = c.SetAutoSleepAfter(r.PathValue("name"), time.Duration(*in.AutoSleepAfterSec)*time.Second, from)
		}
		if (in.InteractiveKeepCores != nil || in.InteractiveKeepMemMB != nil) && err == nil {
			err = c.SetInteractiveKeep(r.PathValue("name"), in.InteractiveKeepCores, in.InteractiveKeepMemMB, from)
		}
		for key, on := range map[string]*bool{"windows_vms": in.WindowsVMs, "macos_native": in.MacNative, "macos_vms": in.MacOSVMs, "linux_vm": in.LinuxVM} {
			if on != nil && err == nil {
				err = c.SetCapabilityFrom(r.PathValue("name"), key, *on, from)
			}
		}
		writeJSON(w, answer, err)
	}))
	mux.HandleFunc("DELETE /machines/{name}", withVersion(admin(func(w http.ResponseWriter, r *http.Request) {
		err := c.RemoveMachine(r.PathValue("name"))
		writeJSON(w, map[string]string{"removed": r.PathValue("name")}, err)
	})))
	mux.HandleFunc("POST /submit", withVersion(func(w http.ResponseWriter, r *http.Request) {
		var req SubmitRequest
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		j := req.Job
		j.SealedSecrets = req.SealedSecrets
		// Who submitted is the token's machine, never what the request says;
		// its process id means nothing on this machine.
		j.Submitter = clientMachine(r)
		if j.Submitter != "" {
			j.SubmitterPID = 0
		}
		out, again, err := c.alreadySubmitted(j)
		if err == nil && !again {
			out, err = c.Submit(j)
		}
		writeJSON(w, out, err)
	}))
	mux.HandleFunc("POST /drain", withVersion(admin(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		c.draining = true
		c.drainGen++
		gen := c.drainGen
		c.mu.Unlock()
		// Wait until all running jobs finish. Someone who gives up waiting
		// (the client went away) gets the queue back at once; once drained,
		// a restart is expected within DrainHold, else jobs start again.
		for {
			running, _ := c.store.ListJobsByStates(model.StateRunning)
			if len(running) == 0 {
				go c.liftDrainAfter(gen, DrainHold)
				writeJSON(w, map[string]string{"status": "drained"}, nil)
				return
			}
			select {
			case <-r.Context().Done():
				c.liftDrain(gen, "the drain was given up before it finished")
				return
			case <-time.After(1 * time.Second):
			}
		}
	})))
	mux.HandleFunc("POST /drain/cancel", withVersion(admin(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		gen := c.drainGen
		c.mu.Unlock()
		c.liftDrain(gen, "takt drain --cancel")
		writeJSON(w, map[string]string{"status": "running"}, nil)
	})))
	mux.HandleFunc("GET /jobs/{id}/wait", withVersion(c.onlyKnown(func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		j, err := c.waitRound(r.Context(), id, r.URL.Query().Get("round"))
		if err != nil && r.Context().Err() != nil {
			// Never cancel queued jobs when the coordinator itself is draining/restarting,
			// or when the local submitter process is still alive (it will reconnect).
			c.mu.Lock()
			restarting := c.draining || c.stopping
			c.mu.Unlock()
			if restarting {
				return
			}
			if cur, ok, _ := c.store.GetJob(id); ok && cur.State == model.StateQueued && !cur.Detached {
				if cur.SubmitterPID > 0 && processAlive(cur.SubmitterPID) {
					return
				}
				if c.refuseOthersJob(clientMachine(r), id, "cancel") != nil {
					return // a wait it gave up on is no way to cancel another machine's job
				}
				if cur.Submitter != "" {
					// Another machine's wait crosses the network and may
					// drop and come back: its job lives on a lease (callers.go).
					return
				}
				_ = c.Cancel(id, ReasonRunEnded)
			}
			return
		}
		writeJSON(w, j, err)
	})))
	mux.HandleFunc("GET /jobs/{id}/artifacts", withVersion(c.onlyKnown(c.serveArtifacts)))
	mux.HandleFunc("DELETE /jobs/{id}/artifacts", withVersion(c.serveArtifacts))
	mux.HandleFunc("GET /jobs/{id}/logs", withVersion(c.onlyKnown(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("follow") != "" {
			offset, _ := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
			c.followLog(w, r, r.PathValue("id"), max(offset, 0))
			return
		}
		j, ok, err := c.store.GetJob(r.PathValue("id"))
		if err != nil || !ok {
			http.Error(w, "not found", 404)
			return
		}
		f, err := os.Open(j.LogPath)
		if err != nil {
			return
		}
		defer f.Close()
		if r.URL.Query().Get("marks") == "" { // a client that knows of none
			all := joblog.NewSplitter(w, w)
			_, _ = io.Copy(all, f)
			_ = all.Flush()
			return
		}
		_, _ = io.Copy(w, f)
	})))
	c.addForwardRoutes(mux, withVersion)
	mux.HandleFunc("POST /jobs/{id}/cancel", withVersion(func(w http.ResponseWriter, r *http.Request) {
		reason := "cancelled by user"
		if r.URL.Query().Get("why") == "interrupted" {
			reason = ReasonInterrupted
		}
		if forbidden(w, c.refuseOthersJob(clientMachine(r), r.PathValue("id"), "cancel")) {
			return
		}
		writeJSON(w, map[string]string{"status": "cancelled"}, c.Cancel(r.PathValue("id"), reason))
	}))
	mux.HandleFunc("POST /jobs/{id}/withdraw", withVersion(func(w http.ResponseWriter, r *http.Request) {
		if forbidden(w, c.refuseOthersJob(clientMachine(r), r.PathValue("id"), "cancel")) {
			return
		}
		reason, stop := ReasonWithdrawn, r.URL.Query().Get("stop") != ""
		if stop {
			reason = ReasonInterrupted
		}
		res, err := c.Withdraw(r.PathValue("id"), reason, stop)
		writeJSON(w, res, err)
	}))
	mux.HandleFunc("POST /groups/{id}/cancel", withVersion(func(w http.ResponseWriter, r *http.Request) {
		jobs, _ := c.store.ListGroupJobs(r.PathValue("id"))
		for _, j := range jobs {
			if forbidden(w, c.refuseOthersJob(clientMachine(r), j.ID, "cancel")) {
				return // before any is cancelled
			}
		}
		for _, j := range jobs {
			_ = c.Cancel(j.ID, "group cancelled")
		}
		writeJSON(w, map[string]int{"cancelled": len(jobs)}, nil)
	}))
	mux.HandleFunc("GET /repos/{id}/haves", withVersion(c.repoHaves))
	mux.HandleFunc("POST /repos/{id}/bundle", withVersion(c.repoBundle))
	mux.HandleFunc("POST /repos/{id}/refs", withVersion(c.repoSetRef))
}

func writeJSON(w http.ResponseWriter, v any, err error) {
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func newJobID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s-%s", time.Now().Format("20060102-150405"), hex.EncodeToString(b[:]))
}

// DrainHold is how long a drained coordinator waits for the restart it was
// drained for before it starts jobs again by itself: a drain nothing
// followed (a deploy that stopped at its canary) must not hold the queue.
var DrainHold = 10 * time.Minute

func (c *Coordinator) liftDrainAfter(gen int, d time.Duration) {
	select {
	case <-c.stopCh:
	case <-time.After(d):
		c.liftDrain(gen, fmt.Sprintf("no restart came within %s of the drain", d))
	}
}

// liftDrain lets the coordinator start jobs again, when drain gen is still
// the current one.
func (c *Coordinator) liftDrain(gen int, why string) {
	c.mu.Lock()
	lift := c.draining && c.drainGen == gen
	if lift {
		c.draining = false
	}
	c.mu.Unlock()
	if lift {
		fmt.Fprintf(os.Stderr, "takt: starting jobs again (%s)\n", why)
		c.triggerTick()
	}
}

// largestPlaceable is the most memory, up to want and in 512 MB steps, that
// some online machine would place j with; floor when none can give more.
func (c *Coordinator) largestPlaceable(machines []model.Machine, j model.Job, want, floor int, now time.Time) int {
	for mem := (want / 512) * 512; mem > floor; mem -= 512 {
		n := j.Needs
		n.MemMB = mem
		for _, m := range machines {
			if m.Online && m.EphemeralJob == "" && sched.MachineFitsStatic(m, j, n, now) {
				return mem
			}
		}
	}
	return floor
}
