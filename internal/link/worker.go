package link

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// WorkerConfig is what a worker needs to reach its coordinator; the join
// line writes it once.
type WorkerConfig struct {
	URL string `json:"url"` // https://workstation.local:7743: the address that last worked
	// URLs are every address the coordinator can be reached at (its .local
	// name, its Tailscale name and address): a worker off the LAN still
	// finds it. Configs from before list only URL.
	URLs  []string `json:"urls,omitempty"`
	Token string   `json:"token"` // minted by takt join-command
	// Previous is the credential the machine held when it joined again
	// with a new join line (Hello.Previous), until a link comes up. When
	// the coordinator refuses the new token (a join line used before), the
	// worker goes back to it.
	Previous string `json:"previous,omitempty"`
	Pin      string `json:"pin"`  // sha256//… of the coordinator's key
	Name     string `json:"name"` // the machine's name in Takt
	// Coordinator is the coordinator's machine name, as it said when the
	// link last came up: the CLI names it when it doesn't answer.
	Coordinator string `json:"coordinator,omitempty"`
	// Only older Windows installations set this. New joins require opt-in.
	VMsByDefault bool `json:"vms_by_default,omitempty"`

	// OnLink is told the address a link came up on and the coordinator's
	// name (empty from an older one), to remember them.
	OnLink func(url, coordinator string) `json:"-"`
	// OnCredential is handed the credential the coordinator gives a worker
	// that connected with a join token. It stores it in place of the
	// token; once it returns nil the link dials with it from then on. A
	// worker without it keeps its token.
	OnCredential func(token string) error `json:"-"`
	// OnLocalNetwork is told when macOS's Local Network privacy starts or
	// stops keeping this worker off the LAN (localnet.go).
	OnLocalNetwork func(blocked bool) `json:"-"`
}

// RestartAfter is how long a worker keeps failing to reach the coordinator
// before it exits for its service manager to start it afresh. After the Mac
// moved from a USB adapter to its built-in Ethernet, its running worker timed
// out on every dial while a new process connected at once.
var RestartAfter = 3 * time.Minute

// ErrStuck means the worker gave up dialing so that a fresh process can.
var ErrStuck = errors.New("couldn't reach the coordinator for a while; restarting")

// errRefused marks a link the coordinator refused for its token or name.
var errRefused = errors.New("")

// Addresses lists where to reach the coordinator, best first.
func (c WorkerConfig) Addresses() []string {
	if len(c.URLs) == 0 {
		return []string{c.URL}
	}
	// Each once: a join by approval listed the address it asked at, then
	// the coordinator's own list, which has it again, and the worker
	// logged and dialed the same address twice.
	out := make([]string, 0, len(c.URLs))
	for _, u := range c.URLs {
		if u != "" && !slices.Contains(out, u) {
			out = append(out, u)
		}
	}
	if len(out) == 0 {
		return []string{c.URL}
	}
	return out
}

// Serve keeps the worker connected: it dials, serves the coordinator's
// requests until the link drops, and dials again with backoff. It returns
// when ctx ends, or ErrRevoked when the coordinator removed this machine.
func Serve(ctx context.Context, cfg WorkerConfig, hello Hello, handler http.Handler, logf func(string, ...any)) error {
	backoff := time.Second
	var failingSince time.Time
	addrs := cfg.Addresses()
	cur := 0
	for i, a := range addrs {
		if a == cfg.URL {
			cur = i // start with the address that last worked
		}
	}
	tried := 0
	wentBack, everUp, refused := false, false, ""
	for {
		started := time.Now()
		try := cfg
		try.URL = addrs[cur]
		if cfg.OnCredential != nil {
			try.OnCredential = func(token string) error {
				if err := cfg.OnCredential(token); err != nil {
					return err
				}
				cfg.Token = token // the next dial uses it
				return nil
			}
		}
		up := false
		err := serveOnce(ctx, try, hello, handler, func(coordinator string) {
			up = true
			if wentBack && !everUp && cfg.OnCredential != nil {
				_ = cfg.OnCredential(cfg.Token) // the config holds it again
			}
			everUp = true
			if cfg.OnLink != nil {
				cfg.OnLink(try.URL, coordinator)
			}
		})
		if errors.Is(err, errRefused) && cfg.Previous != "" && !everUp && ctx.Err() == nil {
			// The new join line doesn't join (used before, expired, its
			// name taken): the machine is still what it was before it.
			logf("takt worker: %v; going back to the credential this machine had", err)
			refused, cfg.Token, cfg.Previous, wentBack = cfg.Token, cfg.Previous, "", true
			continue
		}
		if wentBack && !everUp && errors.Is(err, ErrRevoked) {
			// Removed before, and the new line didn't join either: that is
			// a join that failed, not this machine being removed now.
			logf("takt worker: the credential this machine had was removed from the fleet; join with a new line from takt join-command")
			cfg.Token, wentBack, err = refused, false, errors.New("the coordinator refused this machine's join line")
		}
		if errors.Is(err, ErrRevoked) || ctx.Err() != nil {
			return err
		}
		if up {
			// It was linked, then dropped: dial the same address again soon.
			backoff, failingSince, tried = time.Second, time.Time{}, 0
		} else {
			if failingSince.IsZero() {
				failingSince = started
			}
			if time.Since(failingSince) > RestartAfter {
				return fmt.Errorf("%w: %v", ErrStuck, err)
			}
			cur = (cur + 1) % len(addrs)
			if tried++; tried < len(addrs) {
				logf("takt worker: %s didn't answer (%v); trying %s", try.URL, err, addrs[cur])
				continue // the next address at once; back off once all failed
			}
			tried = 0
		}
		logf("takt worker: link to %s lost (%v); dialing again in %s", try.URL, err, backoff)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

func serveOnce(ctx context.Context, cfg WorkerConfig, hello Hello, handler http.Handler, onUp func(coordinator string)) error {
	u, err := url.Parse(cfg.URL)
	if err != nil {
		return err
	}
	host := u.Host
	if u.Port() == "" {
		host = net.JoinHostPort(u.Hostname(), "443")
	}
	d := &tls.Dialer{NetDialer: &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 15 * time.Second}, Config: TLSConfigPinned(cfg.Pin)}
	raw, err := d.DialContext(ctx, Network(host), ResolveLocal(ctx, host))
	err = asLocalNetworkError(dialGOOS, err)
	var remote net.Addr
	if err == nil {
		remote = raw.RemoteAddr()
	}
	noteDial(err, remote, cfg.OnLocalNetwork)
	if err != nil {
		return err
	}
	conn := raw.(*tls.Conn)
	req, _ := http.NewRequest(http.MethodGet, strings.TrimRight(cfg.URL, "/")+ConnectPath, nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", upgrade)
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	req.Header.Set("X-Takt-Machine", hello.Machine)
	req.Header.Set("X-Takt-Version", hello.Version)
	req.Header.Set("X-Takt-OS", hello.OS)
	req.Header.Set("X-Takt-Arch", hello.Arch)
	if hello.VMsByDefault {
		req.Header.Set("X-Takt-VMs-By-Default", "1")
	}
	if cfg.Previous != "" {
		req.Header.Set(PreviousHeader, "Bearer "+cfg.Previous)
	}
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	if err := req.Write(conn); err != nil {
		conn.Close()
		return err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		conn.Close()
		return err
	}
	if resp.StatusCode == http.StatusGone {
		conn.Close()
		return ErrRevoked
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		buf := make([]byte, 512)
		n, _ := resp.Body.Read(buf)
		conn.Close()
		err := fmt.Errorf("coordinator refused the link: %s %s", resp.Status, strings.TrimSpace(string(buf[:n])))
		if resp.StatusCode == http.StatusUnauthorized {
			return fmt.Errorf("%w%w", errRefused, err)
		}
		return err
	}
	_ = conn.SetDeadline(time.Time{})
	if fresh := resp.Header.Get(CredentialHeader); fresh != "" && cfg.OnCredential != nil {
		// Stored before anything else happens on the link. When storing
		// fails the join token still works, and the next connection is
		// handed another.
		_ = cfg.OnCredential(fresh)
	}
	if onUp != nil {
		onUp(resp.Header.Get("X-Takt-Coordinator"))
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			conn.Close()
		case <-done:
		}
	}()
	// The coordinator speaks HTTP/2 with prior knowledge over the upgraded
	// connection; a link quiet for 30 seconds is pinged, and dropped when
	// the ping goes unanswered.
	srv := &http.Server{
		Handler:   handler,
		Protocols: new(http.Protocols),
		// Each forwarded connection (package forward) is a stream of its own.
		HTTP2:       &http.HTTP2Config{MaxConcurrentStreams: 2000, SendPingTimeout: 30 * time.Second, PingTimeout: 15 * time.Second},
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	srv.Protocols.SetUnencryptedHTTP2(true)
	_ = srv.Serve(newConnListener(&bufConn{Conn: conn, r: br}))
	close(done)
	return errors.New("connection closed")
}

// connListener hands http.Server one connection, then waits for it to
// close, so Serve returns when the link ends.
type connListener struct {
	conn   net.Conn
	closed chan struct{}
	once   sync.Once
	taken  atomic.Bool
}

func newConnListener(c net.Conn) *connListener {
	l := &connListener{closed: make(chan struct{})}
	l.conn = &signalConn{Conn: c, closed: func() { l.once.Do(func() { close(l.closed) }) }}
	return l
}

func (l *connListener) Accept() (net.Conn, error) {
	if !l.taken.Swap(true) {
		return l.conn, nil
	}
	<-l.closed
	return nil, net.ErrClosed
}

func (l *connListener) Close() error   { return nil }
func (l *connListener) Addr() net.Addr { return l.conn.LocalAddr() }

// signalConn calls closed once it is closed.
type signalConn struct {
	net.Conn
	closed func()
}

func (c *signalConn) Close() error {
	defer c.closed()
	return c.Conn.Close()
}

// Network is "tcp4" for a .local name: mDNS often answers with an IPv6
// link-local address first, which firewalls opened for the LAN don't cover.
func Network(hostport string) string {
	host, _, _ := net.SplitHostPort(hostport)
	if strings.HasSuffix(strings.ToLower(host), ".local") {
		return "tcp4"
	}
	return "tcp"
}

// ResolveLocal turns a .local name into an IPv4 address through the
// system's resolver (nss-mdns), which Go's own resolver can't use in a
// static binary on Linux. Other names, and failures, pass through.
func ResolveLocal(ctx context.Context, hostport string) string {
	host, port, err := net.SplitHostPort(hostport)
	if err != nil || !strings.HasSuffix(strings.ToLower(host), ".local") || runtime.GOOS != "linux" {
		return hostport
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "getent", "ahostsv4", host).Output()
	if err != nil {
		return hostport
	}
	if f := strings.Fields(string(out)); len(f) > 0 && net.ParseIP(f[0]) != nil {
		return net.JoinHostPort(f[0], port)
	}
	return hostport
}
