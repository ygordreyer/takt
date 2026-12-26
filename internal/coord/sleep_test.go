package coord

import (
	"context"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/power"
)

func ready() *power.Info {
	return &power.Info{Wakeable: true, CanSuspend: true, MAC: "30:c5:99:a8:ed:44", Broadcast: "192.168.50.255"}
}

func powerCoord(t *testing.T) (*Coordinator, chan string, chan string) {
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	slept, woke := make(chan string, 4), make(chan string, 4)
	c.sleepFn = func(n string) error { slept <- n; return nil }
	c.wakeFn = func(_ context.Context, n string) (time.Duration, error) { woke <- n; return 0, nil }
	return c, slept, woke
}

func got(ch chan string) string {
	select {
	case n := <-ch:
		return n
	case <-time.After(time.Second):
		return ""
	}
}

func TestAnIdleAutoSleepMachineSleepsAndQueuedWorkWakesIt(t *testing.T) {
	c, slept, woke := powerCoord(t)
	now := time.Now()
	gpubox := model.Machine{Name: "gpubox", OS: "linux", Online: true, Cores: 12, MemTotalMB: 31000, MemAvailMB: 28000,
		Features: []string{"linux"}, Power: ready(), AutoSleep: true}
	c.mu.Lock()
	c.powerTickLocked([]model.Machine{gpubox}, nil, nil, nil, now) // first sight: idle counts from now
	c.lastBusy["gpubox"] = now.Add(-AutoSleepAfter - time.Minute)
	c.powerTickLocked([]model.Machine{gpubox}, nil, nil, nil, now)
	c.mu.Unlock()
	if got(slept) != "gpubox" {
		t.Fatal("an idle auto-sleep machine didn't sleep")
	}

	// Asleep, and a job only it could run is queued: it's woken, once.
	gpubox.Online, gpubox.AsleepSince = false, now
	job := model.Job{ID: "j", Needs: model.Needs{Cores: 2, MemMB: 2048, Features: []string{"linux"}}}
	c.mu.Lock()
	c.powerTickLocked([]model.Machine{gpubox}, nil, []model.Job{job}, nil, now)
	c.powerTickLocked([]model.Machine{gpubox}, nil, []model.Job{job}, nil, now.Add(time.Second))
	c.mu.Unlock()
	if got(woke) != "gpubox" || got(woke) != "" {
		t.Fatal("queued work didn't wake it exactly once")
	}
}

func TestMachinesThatMustStayAwakeDont(t *testing.T) {
	c, slept, _ := powerCoord(t)
	now := time.Now()
	long := now.Add(-2 * AutoSleepAfter)
	busy := model.Machine{Name: "busy", Online: true, Power: ready(), AutoSleep: true}
	off := model.Machine{Name: "off", Online: true, Power: ready()} // auto-sleep not on
	unwakeable := model.Machine{Name: "mac", Online: true, AutoSleep: true,
		Power: &power.Info{CanSuspend: true, Reason: "USB adapter", Fix: "built-in port"}}
	wanted := model.Machine{Name: "wanted", OS: "linux", Online: true, Cores: 8, MemTotalMB: 16000, MemAvailMB: 15000,
		Features: []string{"linux"}, Power: ready(), AutoSleep: true}
	c.mu.Lock()
	c.lastBusy = map[string]time.Time{"busy": long, "off": long, "mac": long, "wanted": long}
	c.powerTickLocked([]model.Machine{busy, off, unwakeable, wanted},
		[]model.Job{{ID: "r", Machine: "busy"}},
		[]model.Job{{ID: "q", Needs: model.Needs{Cores: 1, MemMB: 512, Features: []string{"linux"}}}}, nil, now)
	c.mu.Unlock()
	if n := got(slept); n != "" {
		t.Fatalf("%s went to sleep", n)
	}
}

func TestSleepRefusesWithTheFix(t *testing.T) {
	c, _, _ := powerCoord(t)
	_ = c.store.UpsertMachine(model.Machine{Name: "build-mac", Online: true,
		Power: &power.Info{CanSuspend: true, Reason: "it reaches the LAN through USB 10/100/1G/2.5G LAN", Fix: "plug the network cable into the Mac's built-in Ethernet port (en0)"}})
	if err := c.Sleep("build-mac"); err == nil || !strings.Contains(err.Error(), "isn't connected") {
		t.Fatalf("not connected: %v", err) // no link in this test
	}
	_ = c.store.UpsertMachine(model.Machine{Name: "workstation", Coordinator: true, Online: true})
	err := c.Sleep("workstation")
	if err == nil || !strings.Contains(err.Error(), "never sleeps") {
		t.Fatalf("the coordinator's machine: %v", err)
	}
	if err := c.SetAutoSleep("build-mac", true, "a test"); err == nil || !strings.Contains(err.Error(), "built-in Ethernet port") {
		t.Fatalf("auto-sleep on an unwakeable Mac: %v", err)
	}
	if _, err := c.Wake(context.Background(), "build-mac"); err == nil || !strings.Contains(err.Error(), "USB") {
		t.Fatalf("wake an unwakeable Mac: %v", err)
	}
}

func TestAWakePacketIsSentFromTheSleepersNetwork(t *testing.T) {
	on := func(string) bool { return true }
	pw := func(bcast string) *power.Info {
		return &power.Info{Wakeable: true, MAC: "30:c5:99:a8:ed:44", Broadcast: bcast}
	}
	home := model.Machine{Name: "gpubox", Power: pw("192.168.50.255")}
	away := model.Machine{Name: "office-pc", Power: pw("10.0.0.255")}
	buddy := model.Machine{Name: "office-mac", Online: true, Power: pw("10.0.0.255")}
	machines := []model.Machine{home, away, buddy}

	if r, err := wakeSender(home, "192.168.50.255", machines, on); err != nil || r != "" {
		t.Fatalf("same network should be the coordinator: %q %v", r, err)
	}
	if r, err := wakeSender(away, "192.168.50.255", machines, on); err != nil || r != "office-mac" {
		t.Fatalf("another network should relay: %q %v", r, err)
	}
	if _, err := wakeSender(away, "192.168.50.255", []model.Machine{home, away}, on); err == nil || !strings.Contains(err.Error(), "no awake machine there") {
		t.Fatalf("nobody to relay: %v", err)
	}
}

func TestTailscaleNamesComeFromItsStatus(t *testing.T) {
	got := parseTailscaleStatus([]byte(`{"BackendState":"Running","Self":{"DNSName":"workstation.tail1234.ts.net.","TailscaleIPs":["100.101.102.103","fd7a:115c::1"]}}`))
	if len(got) != 2 || got[0] != "workstation.tail1234.ts.net" || got[1] != "100.101.102.103" {
		t.Fatalf("%v", got)
	}
	if got := parseTailscaleStatus([]byte(`{"BackendState":"Stopped"}`)); got != nil {
		t.Fatalf("stopped: %v", got)
	}
}

// Ubuntu Server has no mDNS: a join line naming vma.local failed on every
// other machine with "Could not resolve host", so the LAN address leads.
func TestJoinHostsLeaveOutALocalNameThatDoesNotResolve(t *testing.T) {
	lan, ts := []string{"10.10.0.1"}, []string{"vma.tail1234.ts.net", "100.101.102.103"}
	if got := strings.Join(defaultLinkHosts("vma.local", true, lan, ts), ","); got != "vma.local,10.10.0.1,vma.tail1234.ts.net,100.101.102.103" {
		t.Fatalf("resolving name: %s", got)
	}
	if got := strings.Join(defaultLinkHosts("vma.local", false, lan, nil), ","); got != "10.10.0.1" {
		t.Fatalf("name without mDNS: %s", got)
	}
	if got := strings.Join(defaultLinkHosts("vma.local", false, nil, nil), ","); got != "vma.local" {
		t.Fatalf("nothing else to offer: %s", got)
	}
	for name, virtual := range map[string]bool{"docker0": true, "br-3f2a": true, "veth12": true, "virbr0": true, "tailscale0": true, "eth0": false, "enp5s0": false, "wlan0": false, "wg0": false} {
		if virtualInterface(name) != virtual {
			t.Fatalf("%s virtual=%v", name, !virtual)
		}
	}
}

// A Mac woken by a network packet that dozed off again shows as offline,
// not asleep; queued work it could run wakes it anyway.
func TestAnAutoSleepMachineThatDozedOffIsWokenForWork(t *testing.T) {
	c, _, woke := powerCoord(t)
	now := time.Now()
	mac := model.Machine{Name: "build-mac", OS: "darwin", Online: false, Cores: 10, MemTotalMB: 16384,
		Features: []string{"darwin", "macos-vm"}, Power: ready(), AutoSleep: true}
	job := model.Job{ID: "j", Needs: model.Needs{Cores: 2, MemMB: 4096, Features: []string{"darwin"}}}
	c.mu.Lock()
	c.powerTickLocked([]model.Machine{mac}, nil, []model.Job{job}, nil, now)
	c.mu.Unlock()
	if got(woke) != "build-mac" {
		t.Fatal("a dozed-off auto-sleep Mac wasn't woken for its work")
	}
	// Without auto-sleep, an offline machine is just offline: never poked.
	mac.AutoSleep = false
	c2, _, woke2 := powerCoord(t)
	c2.mu.Lock()
	c2.powerTickLocked([]model.Machine{mac}, nil, []model.Job{job}, nil, now)
	c2.mu.Unlock()
	if got(woke2) != "" {
		t.Fatal("an offline machine without auto-sleep was woken")
	}
}
