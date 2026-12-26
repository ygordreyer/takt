package coord

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"takt.now/takt/internal/filelock"
	"takt.now/takt/internal/gitship"
	"takt.now/takt/internal/joblog"
	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/scratch"
	"takt.now/takt/internal/selfupdate"
	"takt.now/takt/internal/worker"
)

// ErrNotJoined is what every call says on a machine that is neither the
// coordinator nor joined to one.
var ErrNotJoined = errors.New("this machine isn't part of a Takt fleet yet. If you were setting Takt up here, setup didn't finish: run the installer again. To join a fleet, run takt join-command on its coordinator and run the line it prints here")

// ClientPath is where the coordinator serves its client API on the port
// workers dial in on, behind a joined machine's token.
const ClientPath = "/client"

// Client talks to the coordinator: over its Unix socket on the coordinator's
// own machine, and over HTTPS with the machine's worker token (pinned to the
// coordinator's key, like the worker's link) on any other joined machine.
type Client struct {
	sock     string // the socket, on the coordinator's machine
	stateDir string
	base     string // http://takt over the socket, https://takt/client over the network
	worker   string // the joined machine, for project preparation only
	token    string // the worker's token, over the network
	where    string // what to name in a connection error
	who      string // the coordinator by name and host, for a person (remote only)
	err      error  // set when there is no coordinator to reach at all
	http     *http.Client
	// coordVersion is the takt version the coordinator named on the last
	// reply that named one; nil before any did.
	coordVersion atomic.Pointer[string]
	// reloadToken reads the machine's token again, and reloaded is what it
	// last returned that differed (retryWithNewToken).
	reloadToken func() string
	reloaded    atomic.Pointer[string]
	// answers are those the coordinator gave, refusals too, and misses the
	// calls that got none.
	answers, misses atomic.Uint64
}

// CoordinatorVersion is the takt version the coordinator named on this
// client's last reply that named one: seen is false before any did.
func (c *Client) CoordinatorVersion() (version string, seen bool) {
	if v := c.coordVersion.Load(); v != nil {
		return *v, true
	}
	return "", false
}

// noteVersion keeps the version a reply named and returns the warning to
// print when it isn't this takt's, "" otherwise. A reply without the header
// (a route the coordinator doesn't have, or something that isn't Takt)
// names no version: it changes nothing and warns of nothing.
func (c *Client) noteVersion(v string) string {
	if v == "" {
		return ""
	}
	c.coordVersion.Store(&v)
	if v == model.BuildVersion {
		return ""
	}
	line := fmt.Sprintf("takt: the coordinator runs %s, this is %s", v, model.BuildVersion)
	if selfupdate.Off() {
		line += "; " + selfupdate.OffEnv + " is set, so install the matching build by hand"
	}
	return line
}

// notInGroupYet is a session that isn't in Takt's group yet (usually its
// person was just added, and the group comes with their next login): no
// call can reach the coordinator, as on a machine that never joined, but
// its words are only what to do (worker.ErrNotInGroup's).
type notInGroupYet struct{ err error }

func (e notInGroupYet) Error() string        { return e.err.Error() }
func (e notInGroupYet) Unwrap() error        { return e.err }
func (e notInGroupYet) Is(target error) bool { return target == ErrNotJoined }

// SeesNoFleet says this session finds no fleet to send jobs to: the
// machine never joined one, or Takt is set up here but this session can't
// use it (another HOME, a sandbox, not in Takt's group yet). It reads only
// local files and asks no coordinator.
func SeesNoFleet(stateDir string) bool {
	return errors.Is(NewClient(stateDir).err, ErrNotJoined)
}

// NewClient picks how to reach the coordinator. An explicit stateDir
// (TAKT_STATE_DIR) or a coordinator's state on this machine means the Unix
// socket. Otherwise the worker config the join line wrote (URL, pinned key,
// token) reaches the coordinator over HTTPS; without one, every call says
// the machine isn't joined.
func NewClient(stateDir string) *Client {
	if stateDir == "" && !IsCoordinatorMachine(DefaultStateDir()) || stateDir == "" && staleCoordinatorState(DefaultStateDir()) {
		cfg, ok, err := worker.JoinedConfig()
		if errors.Is(err, worker.ErrNotInGroup) {
			// Joined, but this session can't use it yet: say only that.
			return &Client{err: notInGroupYet{err}}
		}
		if err != nil {
			return &Client{err: fmt.Errorf("%w (%v)", ErrNotJoined, err)}
		}
		if !ok {
			return &Client{err: ErrNotJoined}
		}
		c := NewRemoteClient(cfg)
		// The worker swaps its join token for a credential of its own when
		// it first connects: a client made before that reads the config
		// again when its token is refused.
		c.reloadToken = func() string {
			if cfg, ok, _ := worker.JoinedConfig(); ok {
				return cfg.Token
			}
			return ""
		}
		return c
	}
	if stateDir == "" {
		stateDir = DefaultStateDir()
	}
	sock := SocketPath(stateDir)
	return &Client{
		sock:     sock,
		stateDir: stateDir,
		base:     "http://takt",
		where:    sock,
		http: &http.Client{
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", sock)
				},
			},
		},
	}
}

// IsCoordinatorMachine says whether stateDir holds a coordinator's state:
// its database, or its socket while it runs.
func IsCoordinatorMachine(stateDir string) bool {
	// The socket by its own path: on Windows' system install it is in a
	// folder of its own, the one part of Takt's state its people may open.
	for _, p := range []string{filepath.Join(stateDir, "takt.db"), SocketPath(stateDir)} {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

// staleCoordinatorState says this machine holds a coordinator's database
// but no coordinator's socket, and has joined another coordinator: what a
// machine that once ran a fleet of its own looks like after joining one.
// Its CLI reaches the fleet it joined, never the socket that isn't there
// (which would fail, and then run jobs here, outside the fleet).
func staleCoordinatorState(stateDir string) bool {
	if _, err := os.Stat(SocketPath(stateDir)); err == nil {
		return false
	}
	if _, err := os.Stat(filepath.Join(stateDir, "takt.db")); err != nil {
		return false
	}
	cfg, ok, err := worker.JoinedConfig()
	if !ok || err != nil {
		return false
	}
	// The coordinator's own worker joins it at a loopback address: there
	// the database is the live coordinator's, down or not.
	u, err := url.Parse(cfg.URL)
	if err != nil {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	return u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback())
}

// NewRemoteClient reaches the coordinator over HTTPS with a joined
// machine's worker identity: its token, and the coordinator's key pinned
// at join. It tries each of the coordinator's addresses, starting with the
// one that last worked.
func NewRemoteClient(cfg link.WorkerConfig) *Client {
	addrs := cfg.Addresses()
	cur := new(atomic.Int32)
	for i, a := range addrs {
		if a == cfg.URL {
			cur.Store(int32(i))
		}
	}
	tlsCfg := link.TLSConfigPinned(cfg.Pin)
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		start := int(cur.Load())
		var errs []string
		for k := range addrs {
			i := (start + k) % len(addrs)
			u, err := url.Parse(addrs[i])
			if err != nil {
				errs = append(errs, err.Error())
				continue
			}
			host := u.Host
			if u.Port() == "" {
				host = net.JoinHostPort(u.Hostname(), "443")
			}
			d := &tls.Dialer{NetDialer: &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 15 * time.Second}, Config: tlsCfg}
			conn, err := d.DialContext(ctx, link.Network(host), link.ResolveLocal(ctx, host))
			if err == nil {
				cur.Store(int32(i))
				return conn, nil
			}
			errs = append(errs, addrs[i]+": "+err.Error())
			if ctx.Err() != nil {
				break
			}
		}
		return nil, errors.New(strings.Join(errs, "; "))
	}
	return &Client{
		base:   "https://takt" + ClientPath,
		token:  cfg.Token,
		worker: tokenName(cfg.Name),
		where:  strings.Join(addrs, ", "),
		who:    coordinatorWho(cfg),
		http: &http.Client{
			Transport: &http.Transport{
				DialTLSContext:      dial,
				MaxIdleConnsPerHost: 4,
				IdleConnTimeout:     90 * time.Second,
			},
		},
	}
}

// Remote says whether this client reaches the coordinator over the network.
func (c *Client) Remote() bool { return c.token != "" }

func (c *Client) newRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	if c.err != nil {
		return nil, c.err
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return nil, err
	}
	if tok := c.currentToken(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	return req, nil
}

// UnreachableError is a call that never got an answer from the
// coordinator: nothing listens, the socket is missing, the connection
// broke or timed out.
type UnreachableError struct {
	msg string
	err error
	// Who names the coordinator for a person: "fresh-debian, 192.168.77.10",
	// its host alone, or "" for the coordinator on this machine.
	Who string
}

func (e *UnreachableError) Error() string { return e.msg }
func (e *UnreachableError) Unwrap() error { return e.err }

// Plain is one line a person reads: which coordinator doesn't answer,
// with no URL or dial error (Error has those, for -v).
func (e *UnreachableError) Plain() string {
	if e.Who == "" {
		return "the coordinator on this machine doesn't answer"
	}
	return "the coordinator (" + e.Who + ") doesn't answer"
}

// UnreachablePlain is err's Plain line when it is an unreachable
// coordinator, and a line naming none when it lost its type on the way.
func UnreachablePlain(err error) string {
	var u *UnreachableError
	if errors.As(err, &u) {
		return u.Plain()
	}
	return "the coordinator doesn't answer"
}

// coordinatorWho names the coordinator cfg reaches for a person: its
// machine name (as it said when the worker last linked up) and the host
// it answered at, each once.
func coordinatorWho(cfg link.WorkerConfig) string {
	host := ""
	if u, err := url.Parse(cfg.URL); err == nil {
		host = u.Hostname()
	}
	name := cfg.Coordinator
	switch {
	case name == "" || strings.EqualFold(name, host) || strings.HasPrefix(strings.ToLower(host), strings.ToLower(name)+"."):
		return host
	case host == "":
		return name
	}
	return name + ", " + host
}

// RefusedError is the coordinator's answer to a call it turned down (an
// HTTP error status): it is up, and Msg says why.
type RefusedError struct {
	Method, Path string
	Status       int
	Msg          string
}

func (e *RefusedError) Error() string {
	return fmt.Sprintf("coordinator %s %s: %s", e.Method, e.Path, e.Msg)
}

// SkewError is a call the coordinator turned down because it runs another
// takt than this one and doesn't understand the call: a field it doesn't
// know, or an endpoint it doesn't have. It is a refusal (nothing ran),
// never "unreachable", so no one runs the job in place over it.
type SkewError struct {
	Client, Coordinator string // the two versions
	What                string // what the coordinator doesn't know
	Refused             *RefusedError
}

func (e *SkewError) Error() string {
	coordinator := e.Coordinator
	if coordinator == "" {
		coordinator = "an older takt"
	}
	return fmt.Sprintf("version skew: this takt is %s and the coordinator runs %s, which doesn't know %s, so nothing ran. "+
		"The coordinator and its workers update together: tell the user Takt needs updating (or wait for an update in progress to finish), then run this again. "+
		"Never run the work in your session instead.", e.Client, coordinator, e.What)
}

func (e *SkewError) Unwrap() error { return e.Refused }

// skewOf is the SkewError a refusal means when the coordinator (running
// version, from its header) didn't understand the call, nil otherwise.
func skewOf(r *RefusedError, version string) *SkewError {
	what := ""
	switch {
	case r.Status == http.StatusBadRequest && strings.HasPrefix(r.Msg, "json: unknown field "):
		what = "the field " + strings.TrimPrefix(r.Msg, "json: unknown field ")
	case r.Status == http.StatusNotFound && r.Msg == "404 page not found" && version != model.BuildVersion:
		what = r.Method + " " + r.Path
	default:
		return nil
	}
	return &SkewError{Client: model.BuildVersion, Coordinator: version, What: what, Refused: r}
}

// currentToken is the token to send: the one read again after a refusal,
// else the one the client was made with.
func (c *Client) currentToken() string {
	if t := c.reloaded.Load(); t != nil {
		return *t
	}
	return c.token
}

// retryWithNewToken sends req again when the machine's config holds
// another token than the one just refused, and the request can be sent
// twice. nil means it can't help.
func (c *Client) retryWithNewToken(req *http.Request) *http.Response {
	if c.reloadToken == nil {
		return nil
	}
	fresh := c.reloadToken()
	if fresh == "" || fresh == c.currentToken() {
		return nil
	}
	again := req.Clone(req.Context())
	if req.Body != nil && req.Body != http.NoBody {
		if req.GetBody == nil {
			return nil
		}
		body, err := req.GetBody()
		if err != nil {
			return nil
		}
		again.Body = body
	}
	c.reloaded.Store(&fresh)
	again.Header.Set("Authorization", "Bearer "+fresh)
	resp, err := c.http.Do(again)
	if err != nil {
		return nil
	}
	return resp
}

func (c *Client) do(req *http.Request) (*http.Response, error) {
	resp, err := c.http.Do(req)
	if err == nil && resp.StatusCode == http.StatusUnauthorized && c.Remote() {
		if again := c.retryWithNewToken(req); again != nil {
			resp.Body.Close()
			resp = again
		}
	}
	if err != nil {
		c.misses.Add(1)
		hint := " (is `takt serve` running?)"
		if c.Remote() {
			hint = " (is the coordinator up and reachable from here?)"
		}
		return nil, &UnreachableError{msg: fmt.Sprintf("connect to takt coordinator (%s): %v%s", c.where, err, hint), err: err, Who: c.who}
	}
	c.answers.Add(1)
	if resp.StatusCode == http.StatusUnauthorized && c.Remote() {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		return nil, fmt.Errorf("the coordinator refused this machine's token: %s", strings.TrimSpace(string(msg)))
	}
	return resp, nil
}

func (c *Client) doJSON(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := c.newRequest(ctx, method, path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	v := resp.Header.Get("X-Takt-Version")
	if line := c.noteVersion(v); line != "" {
		SayVersionOnce(line)
	}
	if resp.StatusCode >= 400 {
		msg, _ := io.ReadAll(resp.Body)
		refused := &RefusedError{Method: method, Path: path, Status: resp.StatusCode, Msg: strings.TrimSpace(string(msg))}
		if skew := skewOf(refused, v); skew != nil {
			return skew
		}
		return refused
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

func (c *Client) Submit(ctx context.Context, j model.Job) (model.Job, error) {
	if why := j.LocalMismatch(runtime.GOOS); why != "" {
		return model.Job{}, errors.New(why)
	}
	if j.ID == "" {
		j.ID = newJobID()
	}
	j.InsideJobs = worker.InsideJobs()
	req := SubmitRequest{
		Job:           j,
		SealedSecrets: j.SealedSecrets,
	}
	var out model.Job
	err := submitOnce(ctx, j.ID, func(ctx context.Context) error {
		return c.doJSON(ctx, "POST", "/submit", req, &out)
	})
	if err == nil && j.Here && !out.State.Terminal() {
		root := scratch.Root(os.Getenv)
		paths := []string{j.WorkDir, os.Getenv("TAKT_SCRATCH"), os.Getenv("TMPDIR"), j.Command}
		if e := scratch.LeaseReferences(root, out.ID, append(paths, j.Env...)...); e != nil {
			note(ctx, "warning: could not protect scratch for job %s: %v", out.ID, e)
		}
	}
	return out, err
}

// Wait waits for the job's end, through any absence of the coordinator that
// is shorter than GoneAfter.
func (c *Client) Wait(ctx context.Context, jobID string) (model.Job, error) {
	ctx, done := c.Attend(ctx, nil)
	defer done()
	j, err := c.waitEnd(ctx, jobID)
	return j, goneOr(ctx, err)
}

func (c *Client) waitEnd(ctx context.Context, jobID string) (model.Job, error) {
	backoff := 200 * time.Millisecond
	for {
		out, again, err := c.waitOnce(ctx, jobID)
		switch {
		case err == nil && !again:
			return out, nil
		case err == nil:
			backoff = 200 * time.Millisecond
			continue
		case ctx.Err() != nil || !again:
			return model.Job{}, err
		}
		// Coordinator may be restarting (e.g. deploy-local); reconnect and keep waiting.
		select {
		case <-ctx.Done():
			return model.Job{}, ctx.Err()
		case <-time.After(backoff):
		}
		if backoff < time.Second {
			backoff *= 2
			if backoff > time.Second {
				backoff = time.Second
			}
		}
	}
}

// Unreachable says whether err is a call the coordinator never answered;
// an answer that refuses (RefusedError) is never one, and neither is a submit
// it may have taken (SubmitUnansweredError).
func Unreachable(err error) bool {
	var refused *RefusedError
	var unanswered *SubmitUnansweredError
	if err == nil || errors.As(err, &refused) || errors.As(err, &unanswered) {
		return false
	}
	var unreachable *UnreachableError
	return errors.As(err, &unreachable) || strings.Contains(err.Error(), "connect to takt coordinator")
}

func isTransientCoordError(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "connect to takt coordinator") ||
		strings.Contains(s, "EOF") ||
		strings.Contains(s, "connection refused") ||
		strings.Contains(s, "connection reset") ||
		strings.Contains(s, "broken pipe") ||
		strings.Contains(s, "no such file or directory")
}

func (c *Client) Status(ctx context.Context) (model.StatusSummary, error) {
	var out model.StatusSummary
	err := c.doJSON(ctx, "GET", "/status", nil, &out)
	return out, err
}

func (c *Client) Machines(ctx context.Context) ([]model.Machine, error) {
	var out []model.Machine
	err := c.doJSON(ctx, "GET", "/machines", nil, &out)
	return out, err
}

func (c *Client) Cancel(ctx context.Context, jobID string) error {
	return c.doJSON(ctx, "POST", "/jobs/"+jobID+"/cancel", nil, nil)
}

// CancelInterrupted cancels a job its takt run waited for, because someone
// pressed Ctrl+C there, so the job says so (ReasonInterrupted).
func (c *Client) CancelInterrupted(ctx context.Context, jobID string) error {
	return c.doJSON(ctx, "POST", "/jobs/"+jobID+"/cancel?why=interrupted", nil, nil)
}

func (c *Client) CancelGroup(ctx context.Context, groupID string) error {
	return c.doJSON(ctx, "POST", "/groups/"+groupID+"/cancel", nil, nil)
}

// JoinCommand asks the coordinator for the lines that join a machine (one
// token for both), and the addresses it answers at. PowerShell is empty
// from a coordinator older than Windows workers.
func (c *Client) JoinCommand(ctx context.Context, opts JoinOptions) (JoinLines, []string, error) {
	var out struct {
		Line          string   `json:"line"`
		WindowsLine   string   `json:"windows_line"`
		Installed     string   `json:"installed_line"`
		InstalledRoot string   `json:"installed_root_line"`
		Hosts         []string `json:"hosts"`
		NotUsed       bool     `json:"not_used"`
		Host          string   `json:"host"`
		Replace       bool     `json:"replace"`
	}
	var body any
	if opts != (JoinOptions{}) {
		body = opts
	}
	if err := c.doJSON(ctx, "POST", "/join-command", body, &out); err != nil {
		return JoinLines{}, nil, err
	}
	// A coordinator from before these options ignores them, and its line
	// would join a machine that takes fleet jobs at once: say so instead.
	if (opts.NotUsed && !out.NotUsed) || (opts.Host != "" && out.Host != opts.Host) {
		return JoinLines{}, nil, errors.New("this coordinator runs an older Takt that can't make that join line (--not-used, --host); update it first")
	}
	if opts.Replace && !out.Replace {
		return JoinLines{}, nil, errors.New("this coordinator runs an older Takt that can't make that join line (--replace); update it first")
	}
	return JoinLines{Sh: out.Line, PowerShell: out.WindowsLine, Installed: out.Installed, InstalledRoot: out.InstalledRoot}, out.Hosts, nil
}

// JoinSelf is the worker config that joins the coordinator's own machine,
// as name, from its socket.
func (c *Client) JoinSelf(ctx context.Context, name string) (link.WorkerConfig, error) {
	var cfg link.WorkerConfig
	err := c.doJSON(ctx, "POST", "/join-self?name="+url.QueryEscape(name), nil, &cfg)
	return cfg, err
}

// DrainMachine drains a machine (on): no new job, and the ones running
// there finish; with remove, Takt removes it once they have. Off ends a drain.
func (c *Client) DrainMachine(ctx context.Context, name string, on, remove bool) (DrainResult, error) {
	var out DrainResult
	err := c.doJSON(ctx, "POST", "/machines/"+url.PathEscape(name)+"/drain", map[string]bool{"cancel": !on, "remove": remove}, &out)
	return out, err
}

// RemoveMachine forgets a machine and revokes its tokens.
func (c *Client) RemoveMachine(ctx context.Context, name string) error {
	return c.doJSON(ctx, "DELETE", "/machines/"+url.PathEscape(name), nil, nil)
}

// Sleep puts a machine to sleep.
func (c *Client) Sleep(ctx context.Context, name string) error {
	return c.doJSON(ctx, "POST", "/machines/"+url.PathEscape(name)+"/sleep", nil, nil)
}

// Wake wakes a machine and returns how long it took to come back.
func (c *Client) Wake(ctx context.Context, name string) (time.Duration, error) {
	var out struct {
		TookSec float64 `json:"took_sec"`
	}
	err := c.doJSON(ctx, "POST", "/machines/"+url.PathEscape(name)+"/wake", nil, &out)
	return time.Duration(out.TookSec * float64(time.Second)), err
}

// SetInteractive turns a machine's Interactive mode on or off, and says what
// came of it for the jobs running there, a line each (none: the coordinator
// is too old to say).
func (c *Client) SetInteractive(ctx context.Context, name string, on bool) ([]string, error) {
	var out struct {
		Said []string `json:"interactive_said"`
	}
	err := c.doJSON(ctx, "POST", "/machines/"+url.PathEscape(name)+"/settings", map[string]bool{"interactive": on}, &out)
	return out.Said, err
}

// SetCapability turns one of what a machine runs on or off: windows_vms,
// macos_vms or linux_vm.
func (c *Client) SetCapability(ctx context.Context, name, key string, on bool) error {
	return c.doJSON(ctx, "POST", "/machines/"+url.PathEscape(name)+"/settings", map[string]bool{key: on}, nil)
}

// SetCapabilityFromMCP is SetCapability for an agent's MCP session: the
// coordinator logs the change as from MCP (session).
func (c *Client) SetCapabilityFromMCP(ctx context.Context, name, key string, on bool, session string) error {
	return c.doJSON(ctx, "POST", "/machines/"+url.PathEscape(name)+"/settings", map[string]any{key: on, "mcp": sessionLabel(session)}, nil)
}

// Capabilities says what the fleet can run: each capability a job can ask
// for, the machines that run it now, those that could after a change, and
// why none can.
func (c *Client) Capabilities(ctx context.Context) (FleetCapabilities, error) {
	var out FleetCapabilities
	err := c.doJSON(ctx, "GET", "/capabilities", nil, &out)
	return out, err
}

// SetAutoSleep turns a machine's auto-sleep on or off.
func (c *Client) SetAutoSleep(ctx context.Context, name string, on bool) error {
	return c.doJSON(ctx, "POST", "/machines/"+url.PathEscape(name)+"/settings", map[string]bool{"auto_sleep": on}, nil)
}

// SetSubmit turns on or off whether commands on a machine may send jobs to
// other machines. The coordinator takes it from its own machine only.
func (c *Client) SetSubmit(ctx context.Context, name string, on bool) error {
	return c.doJSON(ctx, "POST", "/machines/"+url.PathEscape(name)+"/settings", map[string]bool{"submit": on}, nil)
}

// SetAutoSleepAfter sets how long a machine stays idle before auto-sleep
// puts it to sleep; 0 is Takt's own time again.
func (c *Client) SetAutoSleepAfter(ctx context.Context, name string, after time.Duration) error {
	return c.doJSON(ctx, "POST", "/machines/"+url.PathEscape(name)+"/settings", map[string]int{"auto_sleep_after_sec": int(after / time.Second)}, nil)
}

// SetInteractiveKeep sets the cores and the memory Interactive mode keeps
// on a machine for the person at it. A nil one stays as it is; 0 is Takt's
// own share again.
func (c *Client) SetInteractiveKeep(ctx context.Context, name string, cores, memMB *int) error {
	body := map[string]int{}
	if cores != nil {
		body["interactive_keep_cores"] = *cores
	}
	if memMB != nil {
		body["interactive_keep_mem_mb"] = *memMB
	}
	return c.doJSON(ctx, "POST", "/machines/"+url.PathEscape(name)+"/settings", body, nil)
}

// SetPaused stops using a machine (on), or uses it again. An empty name
// means this machine, which works on a joined machine (its token names it).
func (c *Client) SetPaused(ctx context.Context, name string, on bool) (PauseResult, error) {
	path := "/resume"
	if on {
		path = "/pause"
	}
	var out PauseResult
	err := c.doJSON(ctx, "POST", path, map[string]string{"machine": name}, &out)
	return out, err
}

// CheckAgain has a machine probed now, its power settings detected afresh,
// and returns it as status shows it.
func (c *Client) CheckAgain(ctx context.Context, name string) (model.MachineStatus, error) {
	var out model.MachineStatus
	err := c.doJSON(ctx, "POST", "/machines/"+url.PathEscape(name)+"/check", nil, &out)
	return out, err
}

func (c *Client) Drain(ctx context.Context) error {
	return c.doJSON(ctx, "POST", "/drain", nil, nil)
}

// PendingPairs lists the machines asking to join.
func (c *Client) PendingPairs(ctx context.Context) ([]PairRequest, error) {
	var out []PairRequest
	err := c.doJSON(ctx, "GET", "/pairs", nil, &out)
	return out, err
}

// DecidePair approves or denies the machine asking to join with code.
func (c *Client) DecidePair(ctx context.Context, code string, approve bool) (PairRequest, error) {
	d := "deny"
	if approve {
		d = "approve"
	}
	var out PairRequest
	err := c.doJSON(ctx, "POST", "/pairs/"+url.PathEscape(code)+"/"+d, nil, &out)
	return out, err
}

// JoinCode mints a join code, the word the installer takes instead of
// asking to join.
// TunnelKey is the public key the coordinator's SSH tunnels log in with.
func (c *Client) TunnelKey(ctx context.Context) (string, error) {
	var out struct{ Key string }
	err := c.doJSON(ctx, "GET", "/tunnel-key", nil, &out)
	return out.Key, err
}

// AddTunnel has the coordinator keep a reverse SSH tunnel to a machine.
func (c *Client) AddTunnel(ctx context.Context, t Tunnel) error {
	return c.doJSON(ctx, "POST", "/tunnels", t, nil)
}

func (c *Client) JoinCode(ctx context.Context, opts JoinOptions) (string, error) {
	var out struct {
		Code string `json:"code"`
	}
	err := c.doJSON(ctx, "POST", "/join-code", opts, &out)
	return out.Code, err
}

// CancelDrain lets a drained coordinator start jobs again.
func (c *Client) CancelDrain(ctx context.Context) error {
	return c.doJSON(ctx, "POST", "/drain/cancel", nil, nil)
}

// Logs is a job's whole log as a person reads it: its output, and what
// Takt said of it.
func (c *Client) Logs(ctx context.Context, jobID string) (string, error) {
	log, err := c.MarkedLogs(ctx, jobID)
	return joblog.Plain(log), err
}

// MarkedLogs is a job's log with Takt's own lines marked (joblog.Split
// takes them out of the job's output).
func (c *Client) MarkedLogs(ctx context.Context, jobID string) (string, error) {
	var b strings.Builder
	err := c.StreamLogs(ctx, jobID, &b)
	return b.String(), err
}

// StreamLogs copies a job's marked log to w as the coordinator sends it.
func (c *Client) StreamLogs(ctx context.Context, jobID string, w io.Writer) error {
	req, err := c.newRequest(ctx, "GET", "/jobs/"+url.PathEscape(jobID)+"/logs?marks=1", nil)
	if err != nil {
		return err
	}
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		msg, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("%s", strings.TrimSpace(string(msg)))
	}
	_, err = io.Copy(w, resp.Body)
	return err
}

// writeBundle is gitship.WriteBundle; tests make git fail part way.
var writeBundle = gitship.WriteBundle

// snapshotLockDir holds the locks that make this person's pushes of one
// repository take turns: in their own cache directory, which they can
// write on a system install too.
var snapshotLockDir = func() string {
	dir, err := os.UserCacheDir()
	if err != nil {
		dir = os.TempDir()
	}
	return filepath.Join(dir, "takt", "snapshot-locks")
}

type uploadKey struct{}

// ForJob says which job the snapshots pushed under ctx are for, so the
// coordinator can show the job as uploading while they travel.
func ForJob(ctx context.Context, j *model.Job) context.Context {
	return context.WithValue(ctx, uploadKey{}, j)
}

// uploadQuery names the job a bundle is for, and about how big the bundle
// is, in the request's query.
func uploadQuery(ctx context.Context, estimate int64) string {
	j, _ := ctx.Value(uploadKey{}).(*model.Job)
	if j == nil {
		return ""
	}
	q := url.Values{"name": {j.Kind}, "project": {j.Project}, "priority": {strconv.Itoa(int(j.Priority))}, "by": {j.RequestedBy}}
	if estimate > 0 {
		q.Set("estimate", strconv.FormatInt(estimate, 10))
	}
	return "?" + q.Encode()
}

// PushSnapshot puts commit sha of the repository at repoRoot into the
// coordinator's copy of repoID at ref, for workers to fetch. On the
// coordinator's machine that is a git push into its bare repository; from
// any other machine it is a bundle over HTTPS of what the coordinator lacks.
func (c *Client) PushSnapshot(ctx context.Context, repoRoot, repoID, ref, sha string) error {
	if c.err != nil {
		return c.err
	}
	if !c.Remote() && ownsState(c.stateDir) {
		return gitship.PushSnapshot(repoRoot, filepath.Join(c.stateDir, "repos", repoID+".git"), ref, sha)
	}
	if !gitship.ValidSnapRef.MatchString(ref) || !gitship.ValidRepoID.MatchString(repoID) {
		return fmt.Errorf("bad snapshot %s %s of %s", ref, sha, repoID)
	}
	// One push of a repository at a time from this machine: agents start
	// several jobs of one repository at once (one per worktree), and each
	// would pack the same new objects. The next one asks what the
	// coordinator has once the one before it is done, and usually finds its
	// commits there already.
	if unlock, err := filelock.Lock(filepath.Join(snapshotLockDir(), repoID+".lock")); err == nil {
		defer unlock()
	}
	var haves []string
	if err := c.doJSON(ctx, "GET", "/repos/"+url.PathEscape(repoID)+"/haves", nil, &haves); err != nil {
		return err
	}
	known, empty, err := gitship.BundleBase(repoRoot, sha, haves)
	if err != nil {
		return err
	}
	if empty {
		return c.doJSON(ctx, "POST", "/repos/"+url.PathEscape(repoID)+"/refs", map[string]string{"ref": ref, "sha": sha}, nil)
	}
	// The bundle goes into the request as git writes it, never whole in
	// memory: a big repository's bundle is gigabytes, and this runs in the
	// agent's session. If git fails part way, the pipe breaks the request,
	// so the coordinator reads a truncated body and discards it.
	pr, pw := io.Pipe()
	written := make(chan error, 1)
	go func() {
		err := writeBundle(repoRoot, ref, sha, known, pw)
		_ = pw.CloseWithError(err)
		written <- err
	}()
	req, err := c.newRequest(ctx, "POST", "/repos/"+url.PathEscape(repoID)+"/bundle"+uploadQuery(ctx, gitship.BundleEstimate(repoRoot, sha, known)), pr)
	if err != nil {
		_ = pr.CloseWithError(err)
		<-written
		return err
	}
	req.Header.Set("Content-Type", "application/x-git-bundle")
	resp, err := c.do(req)
	// Whatever the coordinator answered, git stops writing (a broken pipe
	// when the coordinator stopped reading early), and its ref is cleaned up
	// before this returns.
	_ = pr.CloseWithError(errors.New("the coordinator stopped reading the snapshot"))
	gitErr := <-written
	if err != nil {
		if gitErr != nil && !gitship.CutOff(gitErr) {
			return gitErr // git failing is what broke the request
		}
		return err
	}
	defer resp.Body.Close()
	if gitErr != nil && resp.StatusCode < 400 {
		return gitErr
	}
	if resp.StatusCode >= 400 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("the coordinator took no snapshot: %s", strings.TrimSpace(string(msg)))
	}
	return nil
}
