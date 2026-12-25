package coord

import (
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// A job whose size is a guess starts with less on a small machine than on
// a big one, wherever it was before.

func guessMachine(name string, totalGB int) model.Machine {
	return model.Machine{Name: name, OS: "darwin", Arch: "arm64", Cores: 8, MemTotalMB: totalGB * 1024, MemAvailMB: totalGB * 1024 * 3 / 4, MemUnusedMB: totalGB * 1024 * 3 / 4,
		Online: true, AsksToStart: true, Features: []string{"darwin", "arm64", "macos-native"}}
}

func TestAStuckGuessCanGoToASmallerMachine(t *testing.T) {
	c := heldCoordinator(t, MemoryHeld)
	for name, gb := range map[string]int{"big": 64, "small": 8} {
		if err := c.store.UpsertMachine(guessMachine(name, gb)); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	j := model.Job{ID: "a", State: model.StateRunning, Starting: true, Machine: "big", Command: "./anything-unknown", Needs: model.Needs{Features: []string{"darwin"}},
		HoldMemMB: 28 * 1024, CreatedAt: now, StartedAt: now, TriedMachines: []string{"big"}, TriedAt: now}
	if !c.fitsSomewhere(j, now) {
		t.Error("28 GB on the big machine keep it from starting with 2 GB on the small one")
	}
	j.Needs.MemMB = 28 * 1024
	if c.fitsSomewhere(j, now) {
		t.Error("a job that asked for 28 GB fits a machine of 8 GB")
	}
}

func TestAGuessLooksForItsProgramOnSmallMachines(t *testing.T) {
	now := time.Now()
	linux := guessMachine("small", 16)
	linux.OS, linux.Features = "linux", []string{"linux", "arm64"} // where a job can't outgrow its size
	for name, small := range map[string]model.Machine{"grows": guessMachine("small", 4), "clamped": linux} {
		t.Run(name, func(t *testing.T) {
			c := heldCoordinator(t, MemoryHeld)
			big := guessMachine("big", 64)
			big.OS, big.Features = small.OS, small.Features
			for _, m := range []model.Machine{big, small} {
				if err := c.store.UpsertMachine(m); err != nil {
					t.Fatal(err)
				}
			}
			j := model.Job{ID: "a", State: model.StateQueued, Command: "nosuch", Isolation: "native", Needs: model.Needs{Features: small.Features[:1]}, CreatedAt: now, Detached: true,
				Missing: map[string]model.MissingProgram{"big": {Program: "nosuch", At: now}}}
			if err := c.store.SaveJob(j); err != nil {
				t.Fatal(err)
			}
			if !c.fitsSomewhere(j, now) {
				t.Fatal("the small machine can't run the job at all")
			}
			c.scheduleTick()
			if j, _, _ := c.store.GetJob("a"); j.State == model.StateFailed || strings.Contains(j.Reason, "no machine that can run") {
				t.Errorf("gave up before the small machine was asked: %s (%s)", j.State, j.Reason)
			}
		})
	}
}
