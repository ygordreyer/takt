package coord

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
)

// Pressing Interactive reaches the machine's worker at once, so the jobs
// already running there yield (or stop yielding) without waiting for new
// ones; what the worker applied shows in status and in the dashboard's
// answer. A machine that isn't connected keeps its setting and gets it
// when its worker connects again, as after a restart or a reboot.
func TestInteractiveModeIsAppliedLiveOnTheMachine(t *testing.T) {
	type call struct {
		machine string
		on      bool
	}
	var mu sync.Mutex
	connected := map[string]bool{"gpubox": true}
	applied := make(chan call, 8)
	c, err := New(Config{StateDir: t.TempDir(), InteractiveFn: func(ctx context.Context, m model.Machine, on bool) ([]string, error) {
		mu.Lock()
		defer mu.Unlock()
		if !connected[m.Name] {
			return nil, errNotConnected
		}
		applied <- call{m.Name, on}
		return []string{"2 running jobs changed"}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	_ = c.store.UpsertMachine(model.Machine{Name: "gpubox", Online: true, Cores: 12, MemTotalMB: 32768})
	_ = c.store.UpsertMachine(model.Machine{Name: "laptop", Online: true, Cores: 8, MemTotalMB: 16384})
	appliedOn := func(name string) *bool {
		m, _, _ := c.store.GetMachine(name)
		return m.InteractiveApplied
	}

	if said, err := c.SetInteractive("gpubox", true, "a test"); err != nil || !slices.Equal(said, []string{"2 running jobs changed"}) {
		t.Fatalf("%q, %v", said, err)
	}
	if a := appliedOn("gpubox"); a == nil || !*a {
		t.Fatalf("Interactive on wasn't applied on gpubox: %v", a)
	}
	<-applied

	// The dashboard's toggle answers with what the worker applied.
	srv := httptest.NewServer(c.WebHandler())
	defer srv.Close()
	req, _ := http.NewRequest("POST", srv.URL+"/api/interactive", strings.NewReader(`{"machine":"gpubox","on":false}`))
	req.Header.Set("X-Takt", "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Interactive bool  `json:"interactive"`
		Applied     *bool `json:"applied"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	resp.Body.Close()
	if resp.StatusCode != 200 || out.Interactive || out.Applied == nil || *out.Applied {
		t.Fatalf("dashboard Interactive off: %d %+v", resp.StatusCode, out)
	}
	if got := <-applied; got != (call{"gpubox", false}) {
		t.Fatalf("applied %+v", got)
	}

	// A fresh probe keeps what was applied.
	updated := model.Machine{Name: "gpubox", Online: true}
	cur, _, _ := c.store.GetMachine("gpubox")
	keepCoordinatorFields(&updated, cur)
	if updated.InteractiveApplied == nil || *updated.InteractiveApplied {
		t.Fatal("a probe dropped the applied Interactive mode")
	}

	// The laptop's worker isn't connected: the setting sticks, nothing is
	// applied, and status says so (interactive_on without interactive_applied).
	if said, err := c.SetInteractive("laptop", true, "a test"); err != nil || len(said) != 1 || !strings.Contains(said[0], "laptop isn't connected") {
		t.Fatalf("%q, %v", said, err)
	}
	if a := appliedOn("laptop"); a != nil {
		t.Fatalf("applied on a machine that isn't connected: %v", *a)
	}
	st, _ := c.Status()
	for _, m := range st.Machines {
		raw, _ := json.Marshal(m)
		switch m.Name {
		case "laptop":
			if !m.InteractiveOn || strings.Contains(string(raw), "interactive_applied") {
				t.Fatalf("laptop in status: %s", raw)
			}
		case "gpubox":
			if !strings.Contains(string(raw), `"interactive_applied":false`) {
				t.Fatalf("gpubox in status: %s", raw)
			}
		}
	}

	// Its worker connects again: the coordinator sends its Interactive mode.
	mu.Lock()
	connected["laptop"] = true
	mu.Unlock()
	c.linkConnected("laptop", link.Hello{Machine: "laptop", OS: "linux", Arch: "amd64"})
	select {
	case got := <-applied:
		if got != (call{"laptop", true}) {
			t.Fatalf("on connect: %+v", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the laptop's Interactive mode wasn't sent when it connected")
	}
}
