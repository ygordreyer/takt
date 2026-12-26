package coord

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// Interactive mode is on for a laptop nobody set, can be turned off and on from
// the dashboard and by a machine for itself over HTTPS (never for another;
// remoteFleet's joined machine is "gpubox"), survives a fresh probe, and
// shows in status with what it keeps.
func TestInteractiveModeFromTheDashboardAndFromTheMachineItself(t *testing.T) {
	c, cfg := remoteFleet(t)
	_ = c.store.UpsertMachine(model.Machine{Name: "gpubox", Online: true, Cores: 12, MemTotalMB: 32768})
	_ = c.store.UpsertMachine(model.Machine{Name: "laptop", Online: true, Cores: 24, MemTotalMB: 32768, Laptop: true})

	desk := func() map[string]model.MachineStatus {
		st, _ := c.Status()
		out := map[string]model.MachineStatus{}
		for _, m := range st.Machines {
			out[m.Name] = m
		}
		return out
	}
	if d := desk(); !d["laptop"].InteractiveOn || d["laptop"].InteractiveCores != 2 || d["laptop"].InteractiveMemMB != 4096 || d["gpubox"].InteractiveOn {
		t.Fatalf("defaults: laptop %+v, gpubox on %v", d["laptop"].InteractiveOn, d["gpubox"].InteractiveOn)
	}

	srv := httptest.NewServer(c.WebHandler())
	defer srv.Close()
	post := func(body string, header bool) int {
		req, _ := http.NewRequest("POST", srv.URL+"/api/interactive", strings.NewReader(body))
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
	if code := post(`{"machine":"laptop","on":false}`, false); code != http.StatusForbidden {
		t.Fatalf("Interactive mode without the dashboard's header: %d", code)
	}
	if code := post(`{"machine":"laptop","on":false}`, true); code != 200 {
		t.Fatalf("dashboard Interactive off: %d", code)
	}
	if m, _, _ := c.store.GetMachine("laptop"); m.InteractiveMode() || m.Interactive == nil {
		t.Fatal("turning Interactive mode off on a laptop didn't stick")
	}
	// A fresh probe says it is a laptop again; the setting stays.
	updated := model.Machine{Name: "laptop", Online: true, Cores: 24, Laptop: true}
	cur, _, _ := c.store.GetMachine("laptop")
	keepCoordinatorFields(&updated, cur)
	if updated.InteractiveMode() {
		t.Fatal("a probe turned Interactive mode back on")
	}

	cl := NewRemoteClient(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := cl.SetInteractive(ctx, "gpubox", true); err != nil {
		t.Fatalf("gpubox turning on its own Interactive mode: %v", err)
	}
	if m, _, _ := c.store.GetMachine("gpubox"); !m.InteractiveMode() {
		t.Fatal("gpubox's own Interactive mode didn't stick")
	}
	// Any joined machine changes another's settings, unless it isn't trusted.
	if err := c.SetSubmit("gpubox", false, "a test"); err != nil {
		t.Fatal(err)
	}
	if _, err := cl.SetInteractive(ctx, "laptop", true); err == nil || !strings.Contains(err.Error(), "only its own") {
		t.Fatalf("gpubox turning on the laptop's Interactive mode: %v", err)
	}
	if d := desk(); d["laptop"].InteractiveOn || !d["gpubox"].InteractiveOn || d["gpubox"].InteractiveCores != 2 {
		t.Fatalf("after the changes: laptop %v, gpubox %v (%d cores)", d["laptop"].InteractiveOn, d["gpubox"].InteractiveOn, d["gpubox"].InteractiveCores)
	}
}
