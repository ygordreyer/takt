package forward

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"math/rand"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestMain shortens the timings once, before anything runs that reads them.
func TestMain(m *testing.M) {
	pingEvery, silence, keepDetached = 50*time.Millisecond, 500*time.Millisecond, 3*time.Second
	pollWaiting, pollOpen, firstBackoff, drain = 10*time.Millisecond, 20*time.Millisecond, 5*time.Millisecond, time.Second
	os.Exit(m.Run())
}

// network carries a job's connections to an Endpoint over pipes a test cuts.
type network struct {
	ep     Endpoint
	target string

	mu     sync.Mutex
	cut    []func()
	down   bool
	mute   bool // carriers open but bring nothing
	dials  int
	status Status
}

func (n *network) Status(context.Context) (Status, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.status, nil
}

func (n *network) set(f func()) { n.mu.Lock(); f(); n.mu.Unlock() }

func (n *network) Dial(ctx context.Context, port int, name string, resume bool) (io.ReadWriteCloser, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.dials++
	if n.down {
		return nil, errors.New("network down")
	}
	here, there := net.Pipe()
	n.cut = append(n.cut, func() { _ = here.Close(); _ = there.Close() })
	if n.mute {
		return here, nil
	}
	target := n.target
	go func() {
		defer there.Close()
		_ = n.ep.Serve(context.Background(), "job", name, resume, func(ctx context.Context) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", target)
		}, there, there)
	}()
	return here, nil
}

func (n *network) cutAll() {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, f := range n.cut {
		f()
	}
	n.cut = nil
}

func serve(t *testing.T, handle func(*net.TCPConn)) string {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go handle(c.(*net.TCPConn))
		}
	}()
	return ln.Addr().String()
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return portOf(ln.Addr().String())
}

func portOf(addr string) int {
	_, p, _ := net.SplitHostPort(addr)
	n, _ := strconv.Atoi(p)
	return n
}

// open runs a forward of target and returns where it listens.
func open(t *testing.T, n *network) *net.TCPAddr {
	t.Helper()
	port, local := portOf(n.target), freePort(t)
	n.status = Status{State: "running", Running: true, Machine: "worker", Ports: []Port{{Port: port}}}
	said := make(chan string, 10)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); _ = Run(ctx, n, []Want{{local, port}}, nil, func(s string) { said <- s }) }()
	t.Cleanup(func() { cancel(); <-done })
	select {
	case s := <-said:
		addr, err := net.ResolveTCPAddr("tcp", strings.Fields(s)[0])
		if err != nil {
			t.Fatal(err)
		}
		return addr
	case <-time.After(5 * time.Second):
		t.Fatal("no port opened")
		return nil
	}
}

// Both directions keep every byte, in order, while carriers break at random
// moments, and each side's end of output arrives.
func TestAConnectionSurvivesLostCarriers(t *testing.T) {
	const size = 24 << 20
	down, up := make([]byte, size), make([]byte, size/2)
	rnd := rand.New(rand.NewSource(1))
	rnd.Read(down)
	rnd.Read(up)
	upSum := make(chan [32]byte, 1)
	n := &network{target: serve(t, func(c *net.TCPConn) {
		wrote := make(chan struct{})
		defer func() { <-wrote; c.Close() }()
		go func() {
			defer close(wrote)
			_, _ = c.Write(down)
			_ = c.CloseWrite()
		}()
		got, _ := io.ReadAll(c)
		upSum <- sha256.Sum256(got)
	})}
	addr := open(t, n)
	c, err := net.DialTCP("tcp", nil, addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	stop := make(chan struct{})
	cuts := make(chan int, 1)
	go func() {
		i := 0
		for {
			select {
			case <-stop:
				cuts <- i
				return
			case <-time.After(time.Duration(5+rnd.Intn(20)) * time.Millisecond):
				n.cutAll()
				i++
			}
		}
	}()
	go func() { _, _ = c.Write(up); _ = c.CloseWrite() }()
	var got bytes.Buffer
	if _, err := io.Copy(&got, io.TeeReader(c, slowly{})); err != nil {
		t.Fatalf("after %d bytes: %v", got.Len(), err)
	}
	if sha256.Sum256(got.Bytes()) != sha256.Sum256(down) {
		t.Fatalf("received %d bytes of %d, or other ones", got.Len(), len(down))
	}
	select {
	case sum := <-upSum:
		if sum != sha256.Sum256(up) {
			t.Fatal("the server got other bytes")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the server never saw the end")
	}
	close(stop)
	if i := <-cuts; i < 3 {
		t.Fatalf("only %d cuts: the test proves little", i)
	}
	waitHeld(t, n, 0)
}

type slowly struct{}

func (slowly) Write(p []byte) (int, error) {
	time.Sleep(time.Duration(len(p)) * time.Microsecond / 100)
	return len(p), nil
}

func waitHeld(t *testing.T, n *network, want int) {
	t.Helper()
	for i := 0; n.ep.Held() != want; i++ {
		if i > 1000 {
			t.Fatalf("the worker holds %d connections, want %d", n.ep.Held(), want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func echo(c *net.TCPConn) { defer c.Close(); _, _ = io.Copy(c, c) }

func roundTrip(t *testing.T, c net.Conn, msg string) {
	t.Helper()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(c, msg); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, len(msg))
	if _, err := io.ReadFull(c, b); err != nil || string(b) != msg {
		t.Fatalf("got %q, %v", b, err)
	}
}

// A carrier that stays open but brings nothing (a laptop that changed
// networks) is replaced as well.
func TestASilentCarrierIsReplaced(t *testing.T) {
	n := &network{target: serve(t, echo)}
	addr := open(t, n)
	c, err := net.Dial("tcp", addr.String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	roundTrip(t, c, "one")
	n.set(func() { n.mute = true })
	n.cutAll()
	time.Sleep(100 * time.Millisecond)
	n.set(func() { n.mute = false })
	roundTrip(t, c, "two")
}

func TestAnIdleConnectionStaysOnOneCarrier(t *testing.T) {
	n := &network{target: serve(t, echo)}
	c, err := net.Dial("tcp", open(t, n).String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	roundTrip(t, c, "one")
	time.Sleep(3 * silence)
	roundTrip(t, c, "two")
	n.set(func() {
		if n.dials != 1 {
			t.Errorf("%d carriers for an idle connection", n.dials)
		}
	})
}

// When the program here goes away, the job's side sees it, also when that
// happened while no carrier was up.
func TestAClosedClientClosesTheJobsSide(t *testing.T) {
	ended := make(chan error, 2)
	n := &network{target: serve(t, func(c *net.TCPConn) {
		_, _ = c.Write([]byte("hi"))
		_, err := io.Copy(io.Discard, c)
		ended <- err
		c.Close()
	})}
	addr := open(t, n)
	for _, offline := range []bool{false, true} {
		c, err := net.DialTCP("tcp", nil, addr)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(c, make([]byte, 2)); err != nil {
			t.Fatal(err)
		}
		if offline {
			n.set(func() { n.down = true })
			n.cutAll()
		}
		_ = c.SetLinger(0)
		_ = c.Close()
		if offline {
			time.Sleep(50 * time.Millisecond)
			n.set(func() { n.down = false })
		}
		select {
		case <-ended:
		case <-time.After(5 * time.Second):
			t.Fatalf("offline %v: the job's side stayed open", offline)
		}
	}
	waitHeld(t, n, 0)
}

func TestNothingListeningBreaksTheConnection(t *testing.T) {
	target := serve(t, echo)
	n := &network{target: target}
	addr := open(t, n)
	n.set(func() { n.target = "127.0.0.1:1" })
	c, err := net.Dial("tcp", addr.String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil || errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "timeout") {
		t.Fatalf("read: %v", err)
	}
}

// A worker that lost a connection (it restarted) says so: the client's is
// broken, never silently started afresh in the middle.
func TestAForgottenConnectionIsNotStartedAgain(t *testing.T) {
	var dialed atomic.Int32
	n := &network{target: serve(t, func(c *net.TCPConn) { dialed.Add(1); echo(c) })}
	c, err := net.Dial("tcp", open(t, n).String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	roundTrip(t, c, "one")
	n.ep.mu.Lock()
	n.ep.held = nil
	n.ep.mu.Unlock()
	n.cutAll()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil || strings.Contains(err.Error(), "timeout") {
		t.Fatalf("read: %v", err)
	}
	if d := dialed.Load(); d != 1 {
		t.Fatalf("the job's port was dialed %d times", d)
	}
}

// Whatever a peer sends ends its own connection at worst.
func TestAPeerThatBreaksTheProtocol(t *testing.T) {
	for name, frames := range map[string][]byte{
		"confirms what wasn't sent":  append(uintFrame(frameHello, 0), uintFrame(frameAck, 1<<40)...),
		"confirms before it is sent": append(uintFrame(frameHello, 0), uintFrame(frameAck, 5)...),
		"resumes from the future":    uintFrame(frameHello, 9),
		"short hello":                frameOf(frameHello, []byte{1}),
		"data first":                 frameOf(frameData, []byte("x")),
		"huge frame":                 {frameData, 0xff, 0xff, 0xff, 0xff},
		"unknown frame":              append(uintFrame(frameHello, 0), frameOf(99, nil)...),
		"two ends":                   append(append(uintFrame(frameHello, 0), frameOf(frameFin, nil)...), frameOf(frameFin, nil)...),
	} {
		here, app := net.Pipe()
		s := NewSession(here)
		if name == "confirms before it is sent" {
			s.mu.Lock()
			s.out = []byte("hello")
			c := &carrier{wake: make(chan struct{}, 1)}
			s.carrier = c
			s.mu.Unlock()
			s.take(c, frameHello, frames[5:13])
			if s.take(c, frameAck, frames[18:]) {
				t.Errorf("%s: accepted", name)
			}
		} else {
			near, far := net.Pipe()
			go func() { _, _ = io.Copy(io.Discard, far) }()
			go func() { _, _ = far.Write(frames) }()
			done := make(chan error, 1)
			go func() { done <- s.Attach(t.Context(), near, near, func() { near.Close() }) }()
			select {
			case err := <-done:
				if err == nil {
					t.Errorf("%s: ended well", name)
				}
			case <-time.After(5 * time.Second):
				t.Errorf("%s: still attached", name)
			}
			far.Close()
		}
		s.Reset("test over")
		app.Close()
	}
}

func TestADetachedConnectionExpires(t *testing.T) {
	n := &network{target: serve(t, echo)}
	c, err := net.Dial("tcp", open(t, n).String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	roundTrip(t, c, "one")
	n.set(func() { n.down = true })
	n.cutAll()
	waitHeld(t, n, 0)
}

func TestTheForwardEndsWithTheJob(t *testing.T) {
	n := &network{target: serve(t, echo)}
	addr := open(t, n)
	n.set(func() { n.status = Status{State: "done", Over: true} })
	for i := 0; ; i++ {
		c, err := net.Dial("tcp", addr.String())
		if err != nil {
			return
		}
		c.Close()
		if i > 300 {
			t.Fatal("the port here is still open")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Two sessions that both want one port get two: a port something here
// serves is never taken over, on whichever address it listens.
func TestAPortInUseHereIsLeftAlone(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:0", "0.0.0.0:0", "[::1]:0"} {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			t.Logf("%s: %v", addr, err)
			continue
		}
		defer ln.Close()
		taken := portOf(ln.Addr().String())
		got, port, err := listenFrom(taken)
		if err != nil {
			t.Fatal(err)
		}
		defer got.Close()
		if port == taken || port != portOf(got.Addr().String()) || !strings.HasPrefix(got.Addr().String(), "127.0.0.1:") {
			t.Errorf("%s: got %s for %d", addr, got.Addr(), taken)
		}
	}
}

func TestResolveAndParse(t *testing.T) {
	st := Status{Ports: []Port{{Port: 4100, For: 3000}, {Port: 5432}}}
	for want, port := range map[int]int{3000: 4100, 5432: 5432, 80: 0} {
		if got, ok := st.Resolve(want); ok != (port != 0) || ok && got != port {
			t.Errorf("%d: %d, %v", want, got, ok)
		}
	}
	if w, err := ParseWant("8080:3000"); err != nil || w != (Want{8080, 3000}) {
		t.Errorf("%v %v", w, err)
	}
	for _, bad := range []string{"", "x", "0", "70000", "1:", ":1", "1:2:3"} {
		if _, err := ParseWant(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
