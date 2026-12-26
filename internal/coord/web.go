package coord

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"takt.now/takt/internal/sched"
)

//go:embed dashboard.html
var dashboardHTML []byte

// Takt's mark for the dashboard's tab, as files a browser caches by URL:
// an inline data: icon or an HTML page at /favicon.ico leaves the tab blank.
var (
	//go:embed favicon.svg
	faviconSVG []byte
	//go:embed favicon.ico
	faviconICO []byte
	//go:embed apple-touch-icon.png
	appleTouchIcon []byte
)

// DefaultWebAddr binds the live dashboard to localhost only by default.
const DefaultWebAddr = "127.0.0.1:7742"

// WebHandler returns the read-only HTTP handler for the live dashboard and SSE stream.
func (c *Coordinator) WebHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(dashboardHTML)
	})
	icon := func(body []byte, kind string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", kind)
			w.Header().Set("Cache-Control", "public, max-age=86400")
			_, _ = w.Write(body)
		}
	}
	mux.HandleFunc("GET /favicon.svg", icon(faviconSVG, "image/svg+xml"))
	mux.HandleFunc("GET /favicon.ico", icon(faviconICO, "image/x-icon"))
	mux.HandleFunc("GET /apple-touch-icon.png", icon(appleTouchIcon, "image/png"))
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		st, err := c.Status()
		writeJSON(w, st, err)
	})
	// Waking and sleeping a machine, stopping and using it again, auto-sleep,
	// Interactive mode, what it runs and checking its power again are what the dashboard
	// changes. They answer only this machine, and only requests with a
	// header a cross-site form or image can't send, so another site open in
	// the browser can't trigger them.
	type dashReq struct {
		Machine string `json:"machine"`
		On      *bool  `json:"on"`
		Key     string `json:"key,omitempty"` // which capability, for /api/capability
		// The values in a machine's menu; 0 is Takt's own again.
		Seconds *int `json:"seconds,omitempty"` // for /api/auto-sleep-after
		Cores   *int `json:"cores,omitempty"`   // for /api/interactive-keep
		MemMB   *int `json:"mem_mb,omitempty"`  // for /api/interactive-keep
	}
	machineFrom := func(w http.ResponseWriter, r *http.Request, what string) (dashReq, bool) {
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() || r.Header.Get("X-Takt") != "1" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": what + " works only from this machine's dashboard"})
			return dashReq{}, false
		}
		var req dashReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Machine == "" {
			http.Error(w, `{"error":"which machine?"}`, http.StatusBadRequest)
			return dashReq{}, false
		}
		return req, true
	}
	conflict := func(w http.ResponseWriter, err error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
	}
	pause := func(on bool, what string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			req, ok := machineFrom(w, r, what)
			if !ok {
				return
			}
			res, err := c.StopUsing(req.Machine, on)
			if err != nil {
				conflict(w, err)
				return
			}
			writeJSON(w, map[string]any{"machine": res.Machine.Name, "paused_since": res.Machine.PausedSince, "requeued": res.Requeued}, nil)
		}
	}
	// A machine asking to join through the installer: approve or deny it.
	mux.HandleFunc("POST /api/pairs/{code}/{decision}", func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() || r.Header.Get("X-Takt") != "1" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "approving a machine works only from this machine's dashboard"})
			return
		}
		d := r.PathValue("decision")
		if d != "approve" && d != "deny" {
			http.NotFound(w, r)
			return
		}
		if _, err := c.DecidePair(r.PathValue("code"), d == "approve"); err != nil {
			conflict(w, err)
			return
		}
		writeJSON(w, map[string]string{"ok": d}, nil)
	})
	mux.HandleFunc("POST /api/pause", pause(true, "stopping a machine"))
	mux.HandleFunc("POST /api/resume", pause(false, "using a machine again"))
	// "Check again" on the Can't auto-sleep card: probe the machine now,
	// its power settings afresh, and answer it as status shows it.
	mux.HandleFunc("POST /api/check-again", func(w http.ResponseWriter, r *http.Request) {
		req, ok := machineFrom(w, r, "checking a machine again")
		if !ok {
			return
		}
		ms, err := c.CheckAgain(req.Machine)
		if err != nil {
			conflict(w, err)
			return
		}
		writeJSON(w, ms, nil)
	})
	// The same as takt machine set <m> --auto-sleep on|off.
	mux.HandleFunc("POST /api/auto-sleep", func(w http.ResponseWriter, r *http.Request) {
		req, ok := machineFrom(w, r, "changing auto-sleep")
		if !ok {
			return
		}
		if req.On == nil {
			http.Error(w, `{"error":"on or off?"}`, http.StatusBadRequest)
			return
		}
		if err := c.SetAutoSleep(req.Machine, *req.On, "the dashboard ("+r.RemoteAddr+")"); err != nil {
			conflict(w, err)
			return
		}
		writeJSON(w, map[string]any{"machine": req.Machine, "auto_sleep": *req.On}, nil)
	})
	// The same as takt machine set <m> --trusted on|off: whether commands on
	// the machine may send jobs to other machines.
	mux.HandleFunc("POST /api/submit", func(w http.ResponseWriter, r *http.Request) {
		req, ok := machineFrom(w, r, "changing what a machine may submit")
		if !ok {
			return
		}
		if req.On == nil {
			http.Error(w, `{"error":"on or off?"}`, http.StatusBadRequest)
			return
		}
		if err := c.SetSubmit(req.Machine, *req.On, "the dashboard ("+r.RemoteAddr+")"); err != nil {
			conflict(w, err)
			return
		}
		writeJSON(w, map[string]any{"machine": req.Machine, "submit_off": !*req.On}, nil)
	})
	// The same as takt machine set <m> --auto-sleep-after, and --interactive-cores
	// and --interactive-mem: the values in a machine's menu. They answer
	// what the machine has now.
	menuValues := func(name string) map[string]any {
		m, _, _ := c.store.GetMachine(name)
		return map[string]any{"machine": name, "sleep_after_sec": int(m.SleepsAfter() / time.Second), "keep_cores": sched.KeepCores(m), "keep_mem_mb": sched.KeepMemMB(m),
			"interactive_cores": sched.InteractiveCores(m), "interactive_mem_mb": sched.InteractiveMem(m)}
	}
	mux.HandleFunc("POST /api/auto-sleep-after", func(w http.ResponseWriter, r *http.Request) {
		req, ok := machineFrom(w, r, "changing auto-sleep")
		if !ok {
			return
		}
		if req.Seconds == nil {
			http.Error(w, `{"error":"after how long?"}`, http.StatusBadRequest)
			return
		}
		if err := c.SetAutoSleepAfter(req.Machine, time.Duration(*req.Seconds)*time.Second, "the dashboard ("+r.RemoteAddr+")"); err != nil {
			conflict(w, err)
			return
		}
		writeJSON(w, menuValues(req.Machine), nil)
	})
	mux.HandleFunc("POST /api/interactive-keep", func(w http.ResponseWriter, r *http.Request) {
		req, ok := machineFrom(w, r, "changing Interactive mode")
		if !ok {
			return
		}
		if req.Cores == nil && req.MemMB == nil {
			http.Error(w, `{"error":"how much?"}`, http.StatusBadRequest)
			return
		}
		if err := c.SetInteractiveKeep(req.Machine, req.Cores, req.MemMB, "the dashboard ("+r.RemoteAddr+")"); err != nil {
			conflict(w, err)
			return
		}
		writeJSON(w, menuValues(req.Machine), nil)
	})
	// The same as takt machine set <m> --interactive on|off.
	mux.HandleFunc("POST /api/interactive", func(w http.ResponseWriter, r *http.Request) {
		req, ok := machineFrom(w, r, "changing Interactive mode")
		if !ok {
			return
		}
		if req.On == nil {
			http.Error(w, `{"error":"on or off?"}`, http.StatusBadRequest)
			return
		}
		said, err := c.SetInteractive(req.Machine, *req.On, "the dashboard ("+r.RemoteAddr+")")
		if err != nil {
			conflict(w, err)
			return
		}
		// applied is what the machine's worker applied to its running jobs
		// (null: not yet, as for a machine that isn't connected).
		m, _, _ := c.store.GetMachine(req.Machine)
		writeJSON(w, map[string]any{"machine": req.Machine, "interactive": *req.On, "applied": m.InteractiveApplied, "said": said}, nil)
	})
	// The same as takt machine set <m> --windows, --macos or --linux-vm on|off:
	// one of what the machine runs besides containers, from its menu.
	mux.HandleFunc("POST /api/capability", func(w http.ResponseWriter, r *http.Request) {
		req, ok := machineFrom(w, r, "changing what a machine runs")
		if !ok {
			return
		}
		if req.On == nil || req.Key == "" {
			http.Error(w, `{"error":"which setting, on or off?"}`, http.StatusBadRequest)
			return
		}
		if err := c.SetCapabilityFrom(req.Machine, req.Key, *req.On, "the dashboard ("+r.RemoteAddr+")"); err != nil {
			conflict(w, err)
			return
		}
		m, _, _ := c.store.GetMachine(req.Machine)
		writeJSON(w, map[string]any{"machine": req.Machine, "capabilities": m.Capabilities()}, nil)
	})
	// Sleep now: the same as takt sleep <m>.
	mux.HandleFunc("POST /api/sleep", func(w http.ResponseWriter, r *http.Request) {
		req, ok := machineFrom(w, r, "putting a machine to sleep")
		if !ok {
			return
		}
		if err := c.Sleep(req.Machine); err != nil {
			conflict(w, err)
			return
		}
		writeJSON(w, map[string]any{"machine": req.Machine, "asleep": true}, nil)
	})
	mux.HandleFunc("POST /api/wake", func(w http.ResponseWriter, r *http.Request) {
		req, ok := machineFrom(w, r, "waking")
		if !ok {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 4*time.Minute)
		defer cancel()
		took, err := c.Wake(ctx, req.Machine)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"machine": req.Machine, "seconds": int(took.Seconds())}, nil)
	})
	// The order of the machines, as someone dragged them on the dashboard:
	// kept on the coordinator, so every browser shows the same.
	mux.HandleFunc("POST /api/machine-order", func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() || r.Header.Get("X-Takt") != "1" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "ordering machines works only from this machine's dashboard"})
			return
		}
		var req struct {
			Names []string `json:"names"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil || req.Names == nil {
			http.Error(w, `{"error":"which order? send {\"names\": [...]}"}`, http.StatusBadRequest)
			return
		}
		order, err := c.SetMachineOrder(req.Names)
		if err != nil {
			conflict(w, err)
			return
		}
		writeJSON(w, map[string]any{"order": order}, nil)
	})
	// The event log: dismiss a line, or retry what failed (the machine
	// starts it again now).
	event := func(w http.ResponseWriter, r *http.Request, what string) (int64, bool) {
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() || r.Header.Get("X-Takt") != "1" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": what + " works only from this machine's dashboard"})
			return 0, false
		}
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			http.Error(w, `{"error":"which event?"}`, http.StatusBadRequest)
			return 0, false
		}
		return id, true
	}
	mux.HandleFunc("POST /api/events/{id}/dismiss", func(w http.ResponseWriter, r *http.Request) {
		id, ok := event(w, r, "dismissing an event")
		if !ok {
			return
		}
		if err := c.store.DismissEvent(id); err != nil {
			conflict(w, err)
			return
		}
		c.triggerTick()
		writeJSON(w, map[string]any{"id": id, "dismissed": true}, nil)
	})
	mux.HandleFunc("POST /api/events/{id}/retry", func(w http.ResponseWriter, r *http.Request) {
		id, ok := event(w, r, "retrying")
		if !ok {
			return
		}
		if err := c.retryEvent(id); err != nil {
			conflict(w, err)
			return
		}
		writeJSON(w, map[string]any{"id": id, "retrying": true}, nil)
	})
	mux.HandleFunc("GET /events", func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", 500)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")

		send := func() bool {
			st, err := c.Status()
			if err != nil {
				return true
			}
			b, err := json.Marshal(st)
			if err != nil {
				return true
			}
			if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
				return false
			}
			flusher.Flush()
			return true
		}

		if !send() {
			return
		}
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-c.stopCh:
				return
			case <-ticker.C:
				if !send() {
					return
				}
			}
		}
	})
	return ownPage(mux)
}

// ServeWeb starts the read-only live dashboard HTTP/SSE server on addr (local-only by default).
func (c *Coordinator) ServeWeb(ctx context.Context, addr string) error {
	if addr == "" {
		return nil
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: c.WebHandler()}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	err = srv.Serve(ln)
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}

// ownPage refuses a request that reaches the dashboard from this machine
// under another site's name. A page elsewhere can point its own name at
// 127.0.0.1 (DNS rebinding) and would then read the fleet and change
// machines as the dashboard does: the browser sends that page's name as
// Host, and its address as Origin. A shared dashboard (--web 0.0.0.0:7742)
// still answers other machines under whatever name they know it by; they
// can only read.
func ownPage(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		remote, _, _ := net.SplitHostPort(r.RemoteAddr)
		if ip := net.ParseIP(remote); ip != nil && ip.IsLoopback() {
			if !localName(r.Host) {
				http.Error(w, "the dashboard answers this machine only as 127.0.0.1 or localhost", http.StatusForbidden)
				return
			}
			if o := r.Header.Get("Origin"); o != "" {
				if u, err := url.Parse(o); err != nil || u.Host != r.Host {
					http.Error(w, "the dashboard takes requests only from its own page", http.StatusForbidden)
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

// localName says whether a Host header names this machine itself.
func localName(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
