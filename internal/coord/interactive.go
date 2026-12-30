package coord

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/sched"
)

// SetInteractive turns a machine's Interactive mode on or off and logs who
// asked ("the dashboard", "the CLI or MCP"), as SetAutoSleep does. In
// Interactive mode someone uses the machine: Takt leaves 2 of its cores (1 on a
// machine with 4 or fewer) and 4 GB unbooked for them, and runs jobs there at the
// lowest CPU and IO priority. The scheduler books the new headroom from its
// next tick, and the machine's worker applies the new priority at once, to
// the jobs already running there too. said is what came of that, a line each.
func (c *Coordinator) SetInteractive(name string, on bool, from string) (said []string, err error) {
	m, ok, err := c.store.GetMachine(name)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("no machine named %q", name)
	}
	if m.InteractiveMode() != on || m.Interactive == nil {
		state := "off"
		if on {
			state = "on"
		}
		if from == "" {
			from = "an API call"
		}
		fmt.Fprintf(os.Stderr, "takt: Interactive mode %s for %s, from %s\n", state, name, from)
	}
	if err := c.store.SetInteractive(name, on); err != nil {
		return nil, err
	}
	c.triggerTick()
	return c.applyInteractive(name), nil
}

// SetInteractiveKeep sets what Interactive mode keeps on a machine for the
// person at it, and logs who asked. A nil value stays as it is; 0 is Takt's
// own share again. Cores go from 1 to all but one of the machine's, memory
// from sched.MinKeepMemMB to all but that much of it (sched.MaxKeepMemMB).
// The values stay set while Interactive mode is off, and the scheduler books
// by them from its next tick. Nothing is saved when either is out of bounds.
func (c *Coordinator) SetInteractiveKeep(name string, cores, memMB *int, from string) error {
	m, ok, err := c.store.GetMachine(name)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("no machine named %q", name)
	}
	was := m
	if cores != nil {
		switch n := *cores; {
		case n == 0:
		case m.Cores < 2:
			return fmt.Errorf("%s has %d cores, so Interactive mode can't keep any free", name, m.Cores)
		case n < 1 || n > m.Cores-1:
			return fmt.Errorf("Interactive mode can keep 1 to %d of %s's %d cores, not %d", m.Cores-1, name, m.Cores, n)
		}
		m.InteractiveKeepCores = *cores
		if sched.KeepCores(m) == sched.KeepCores(model.Machine{Cores: m.Cores}) {
			m.InteractiveKeepCores = 0 // Takt's own share: nothing to remember
		}
		cores = &m.InteractiveKeepCores
	}
	if memMB != nil {
		switch n, most := *memMB, sched.MaxKeepMemMB(m); {
		case n == 0:
		case most < sched.MinKeepMemMB:
			return fmt.Errorf("%s has %s of memory, too little to set what Interactive mode keeps", name, sched.GB(m.MemTotalMB))
		case n < sched.MinKeepMemMB || n > most:
			return fmt.Errorf("Interactive mode can keep %s to %s of %s's %s of memory, not %s", sched.GB(sched.MinKeepMemMB), sched.GB(most), name, sched.GB(m.MemTotalMB), sched.GB(n))
		}
		m.InteractiveKeepMemMB = *memMB
		if *memMB == sched.InteractiveMemMB {
			m.InteractiveKeepMemMB = 0
		}
		memMB = &m.InteractiveKeepMemMB
	}
	if m.InteractiveKeepCores != was.InteractiveKeepCores || m.InteractiveKeepMemMB != was.InteractiveKeepMemMB {
		if from == "" {
			from = "an API call"
		}
		fmt.Fprintf(os.Stderr, "takt: Interactive mode keeps %d cores and %s on %s (%d and %s before), from %s\n",
			sched.KeepCores(m), sched.GB(sched.KeepMemMB(m)), name, sched.KeepCores(was), sched.GB(sched.KeepMemMB(was)), from)
	}
	if err := c.store.SetInteractiveKeep(name, cores, memMB); err != nil {
		return err
	}
	c.triggerTick()
	if m.InteractiveKeepMemMB != was.InteractiveKeepMemMB {
		c.applyInteractive(name)
	}
	return nil
}

// InteractiveApplyTimeout bounds how long the coordinator waits for a worker to
// apply Interactive mode.
var InteractiveApplyTimeout = 20 * time.Second

// applyInteractive tells name's worker its Interactive mode, so it lowers or raises
// its running jobs right away, records what it applied, and returns what the
// worker said of it, or why it couldn't be told. A
// machine that isn't connected gets it when it connects again; until then
// its worker keeps the mode it last applied, and jobs it starts take the
// mode they were sent with.
func (c *Coordinator) applyInteractive(name string) []string {
	value, _ := c.interactiveSends.LoadOrStore(name, &sync.Mutex{})
	mu := value.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	m, ok, _ := c.store.GetMachine(name)
	if !ok || m.EphemeralJob != "" {
		return nil // a Windows job's own VM has no settings
	}
	on := m.InteractiveMode()
	ctx, cancel := context.WithTimeout(context.Background(), InteractiveApplyTimeout)
	defer cancel()
	fn := c.interactiveFn
	if fn == nil {
		fn = c.applyInteractiveOn
	}
	said, err := fn(ctx, m, on)
	if errors.Is(err, errNotConnected) {
		return []string{name + " isn't connected: the jobs running there change once it is"}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "takt: %s Interactive mode: %v\n", name, err)
		return []string{fmt.Sprintf("the jobs running there may not have changed: %v", err)}
	}
	if len(said) == 0 {
		said = []string{"the jobs running there keep their priority: the Takt on " + name + " is too old to change it"}
	}
	// Read it again: a probe or another setting may have changed it meanwhile.
	cur, ok, _ := c.store.GetMachine(name)
	if !ok || cur.InteractiveMode() != on {
		return said // changed again; that change applies its own
	}
	if cur.InteractiveApplied != nil && *cur.InteractiveApplied == on {
		return said
	}
	_ = c.store.SetInteractiveApplied(name, on)
	return said
}

var errNotConnected = errors.New("not connected")

// applyInteractiveOn applies Interactive mode on m, over its link.
func (c *Coordinator) applyInteractiveOn(ctx context.Context, m model.Machine, on bool) ([]string, error) {
	if c.hub == nil || !c.hub.Connected(m.Name) {
		return nil, errNotConnected
	}
	state := "off"
	if on {
		state = "on"
	}
	var applied []string
	// Older workers accept the same arguments and ignore the optional body.
	keep := strings.NewReader(strconv.Itoa(m.InteractiveKeepMemMB))
	if err := c.hub.Call(ctx, m.Name, []string{"interactive", state}, keep, nil, &applied); err != nil {
		return nil, err
	}
	for _, l := range applied {
		fmt.Fprintf(os.Stderr, "takt: %s Interactive mode: %s\n", m.Name, l)
	}
	return applied, nil
}
