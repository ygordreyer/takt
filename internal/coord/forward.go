package coord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"takt.now/takt/internal/forward"
	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
)

// forwardProtocol is what a forwarded connection upgrades its request to:
// package forward's frames, which the coordinator passes on as they are.
const forwardProtocol = "takt-forward/1"

// The submitter's end sends a ping every few seconds, so a connection
// that brings or takes nothing for this long is dead.
const forwardIdle = 45 * time.Second

// addForwardRoutes serves a job's ports to the machine that submitted it,
// and to no other: trusted machines may cancel each other's jobs, but what
// a job serves (a database, a dev server) is its submitter's alone.
func (c *Coordinator) addForwardRoutes(mux *http.ServeMux, withVersion func(http.HandlerFunc) http.HandlerFunc) {
	mux.HandleFunc("GET /jobs/{id}/ports", withVersion(func(w http.ResponseWriter, r *http.Request) {
		j, ok := c.ownJob(w, r)
		if !ok {
			return
		}
		st := forward.Status{State: string(j.State), Over: j.State.Terminal(), Machine: j.Machine, Wanted: j.ForwardPorts}
		if j.State != model.StateRunning {
			writeJSON(w, st, nil)
			return
		}
		if why := notForwarded(j); why != "" {
			http.Error(w, why, http.StatusConflict)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		err := c.hub.Call(ctx, j.Machine, []string{"ports", j.ID, strconv.Itoa(j.Attempt())}, nil, nil, &st.Ports)
		switch {
		case err == nil:
			st.Running = true
		case link.LinkFailed(err) || ctx.Err() != nil:
			// The job runs on; its ports are back with the link.
		case strings.Contains(err.Error(), "only the ports of native jobs"):
			http.Error(w, j.ID+": "+err.Error(), http.StatusConflict)
			return
		case strings.Contains(err.Error(), "doesn't run ports"):
			http.Error(w, j.Machine+" runs a Takt that can't forward ports", http.StatusConflict)
			return
		default:
			// Its checkout is still on the way, or it just ended.
		}
		writeJSON(w, st, nil)
	}))
	mux.HandleFunc("GET /jobs/{id}/forward", withVersion(c.serveForward))
}

// notForwarded says why a job's ports can't be reached, "" when they can.
func notForwarded(j model.Job) string {
	switch {
	case j.Container != nil:
		return j.ID + " runs in a container: Takt forwards only the ports of native jobs"
	case j.VM != "":
		return j.ID + " runs in a VM: Takt forwards only the ports of native jobs"
	}
	return ""
}

// ownJob is the job a request names, or the run it shares, when the
// machine that asks submitted it; else it answers the refusal.
func (c *Coordinator) ownJob(w http.ResponseWriter, r *http.Request) (model.Job, bool) {
	from := clientMachine(r)
	j, ok, err := c.store.GetJob(r.PathValue("id"))
	for range 5 {
		if err != nil || !ok || j.Submitter != from || j.AttachedTo == "" {
			break
		}
		j, ok, err = c.store.GetJob(j.AttachedTo)
	}
	if err != nil || !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return j, false
	}
	if j.Submitter != from {
		http.Error(w, "only the machine that submitted "+j.ID+" can reach its ports", http.StatusForbidden)
		return j, false
	}
	return j, true
}

func (c *Coordinator) serveForward(w http.ResponseWriter, r *http.Request) {
	j, ok := c.ownJob(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	port, _ := strconv.Atoi(q.Get("port"))
	name := q.Get("name")
	switch {
	case !strings.EqualFold(r.Header.Get("Upgrade"), forwardProtocol):
		http.Error(w, "upgrade to "+forwardProtocol, http.StatusUpgradeRequired)
		return
	case port < 1 || port > 65535 || len(name) < 16 || len(name) > 64:
		http.Error(w, "give port and name", http.StatusBadRequest)
		return
	case j.State.Terminal():
		http.Error(w, j.ID+" ended", http.StatusGone)
		return
	case j.State != model.StateRunning || !c.hub.Connected(j.Machine):
		http.Error(w, j.ID+" can't be reached now", http.StatusServiceUnavailable)
		return
	}
	if why := notForwarded(j); why != "" {
		http.Error(w, why, http.StatusConflict)
		return
	}
	conn, buffered, err := http.NewResponseController(w).Hijack()
	if err != nil {
		http.Error(w, "this connection can't be upgraded", http.StatusHTTPVersionNotSupported)
		return
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Time{})
	if _, err := io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: "+forwardProtocol+"\r\n\r\n"); err != nil {
		return
	}
	how := "new"
	if q.Get("resume") != "" {
		how = "resume"
	}
	// Not under r's context, which a hijacked request loses: the relay ends
	// when either side does.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	args := []string{"forward", j.ID, strconv.Itoa(j.Attempt()), strconv.Itoa(port), name, how}
	in := &idleConn{conn: conn, r: buffered.Reader, gone: cancel}
	_ = c.hub.Call(ctx, j.Machine, args, in, in, nil)
}

// idleConn gives up on a peer that brings or takes nothing for forwardIdle.
type idleConn struct {
	conn net.Conn
	r    io.Reader
	gone func()
}

func (c *idleConn) Read(p []byte) (int, error) {
	_ = c.conn.SetReadDeadline(time.Now().Add(forwardIdle))
	n, err := c.r.Read(p)
	if err != nil {
		c.gone()
	}
	return n, err
}

func (c *idleConn) Write(p []byte) (int, error) {
	_ = c.conn.SetWriteDeadline(time.Now().Add(forwardIdle))
	return c.conn.Write(p)
}

// ForwardJob is job id as its submitter reaches it.
func (c *Client) ForwardJob(id string) forward.Source { return jobPorts{c: c, id: id} }

type jobPorts struct {
	c  *Client
	id string
}

func (p jobPorts) Status(ctx context.Context) (forward.Status, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var st forward.Status
	resp, err := p.get(ctx, "/ports", nil, http.StatusOK)
	if err != nil {
		return st, err
	}
	defer resp.Body.Close()
	err = json.NewDecoder(resp.Body).Decode(&st)
	return st, err
}

func (p jobPorts) Dial(ctx context.Context, port int, name string, resume bool) (io.ReadWriteCloser, error) {
	q := url.Values{"port": {strconv.Itoa(port)}, "name": {name}}
	if resume {
		q.Set("resume", "1")
	}
	// Only the way there is timed: the connection lives as long as it is used.
	ctx, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(20*time.Second, cancel)
	resp, err := p.get(ctx, "/forward?"+q.Encode(), http.Header{"Connection": {"Upgrade"}, "Upgrade": {forwardProtocol}}, http.StatusSwitchingProtocols)
	if err != nil {
		timer.Stop()
		cancel()
		return nil, err
	}
	rw, ok := resp.Body.(io.ReadWriteCloser)
	if !timer.Stop() || !ok {
		resp.Body.Close()
		cancel()
		return nil, errors.New("the coordinator didn't open the connection")
	}
	return &carrierConn{ReadWriteCloser: rw, cancel: cancel}, nil
}

type carrierConn struct {
	io.ReadWriteCloser
	cancel func()
}

func (c *carrierConn) Close() error { defer c.cancel(); return c.ReadWriteCloser.Close() }

// get asks for one of the job's port routes. An answer that stays as it is
// however often one asks is a forward.RefusedError.
func (p jobPorts) get(ctx context.Context, path string, h http.Header, want int) (*http.Response, error) {
	req, err := p.c.newRequest(ctx, http.MethodGet, "/jobs/"+url.PathEscape(p.id)+path, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range h {
		req.Header[k] = v
	}
	resp, err := p.c.do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == want {
		return resp, nil
	}
	defer resp.Body.Close()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	why := strings.TrimSpace(string(msg))
	switch {
	case resp.StatusCode == http.StatusNotFound && strings.Contains(why, "page not found"):
		return nil, &forward.RefusedError{Why: "the coordinator runs a Takt that can't forward ports"}
	case resp.StatusCode == http.StatusNotFound:
		return nil, &forward.RefusedError{Why: "there is no job " + p.id}
	case resp.StatusCode >= 400 && resp.StatusCode < 500:
		return nil, &forward.RefusedError{Why: why}
	}
	return nil, fmt.Errorf("the coordinator answered %s: %s", resp.Status, why)
}
