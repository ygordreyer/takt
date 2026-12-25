package coord

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/forward"
	"takt.now/takt/internal/model"
)

// A job's port reaches the machine that submitted it, through the
// coordinator, and nobody else, the coordinator's own machine included.
func TestForwardReachesOnlyTheSubmitter(t *testing.T) {
	c, cfg := remoteFleet(t)
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer conn.Close(); _, _ = io.Copy(conn, conn) }()
		}
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	calls := testWorkerCalls("builder")
	var ep forward.Endpoint
	calls["ports"] = func(context.Context, []string, io.Reader, io.Writer) (any, error) {
		return []forward.Port{{Port: port, For: 3000}}, nil
	}
	calls["forward"] = func(ctx context.Context, args []string, in io.Reader, out io.Writer) (any, error) {
		return nil, ep.Serve(ctx, args[0], args[3], args[4] == "resume", func(ctx context.Context) (net.Conn, error) {
			return net.Dial("tcp", ln.Addr().String())
		}, in, out)
	}
	drop := linkWorkerCalls(t, c, "builder", false, calls)
	save := func(id, submitter string, change func(*model.Job)) string {
		j := model.Job{ID: id, State: model.StateRunning, Machine: "builder", Submitter: submitter, ForwardPorts: []int{3000}, CreatedAt: time.Now(), StartedAt: time.Now()}
		if change != nil {
			change(&j)
		}
		if err := c.store.SaveJob(j); err != nil {
			t.Fatal(err)
		}
		return id
	}
	mine := save("20261203-101500-00000001", cfg.Name, nil)
	coords := save("20261203-101500-00000002", "", nil)
	boxed := save("20261203-101500-00000003", cfg.Name, func(j *model.Job) { j.Container = &model.Container{} })
	over := save("20261203-101500-00000004", cfg.Name, func(j *model.Job) { j.State = model.StateDone })
	shares := save("20261203-101500-00000005", cfg.Name, func(j *model.Job) { j.AttachedTo = coords })

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cl := NewRemoteClient(cfg)
	st, err := cl.ForwardJob(mine).Status(ctx)
	if err != nil || !st.Running || st.Machine != "builder" {
		t.Fatalf("status %+v, %v", st, err)
	}
	if to, ok := st.Resolve(3000); !ok || to != port {
		t.Fatalf("port 3000 is %d, %v", to, ok)
	}

	here, there := net.Pipe()
	defer here.Close()
	go func() {
		_ = forward.Carry(ctx, there, func(ctx context.Context, name string, resume bool) (io.ReadWriteCloser, error) {
			return cl.ForwardJob(mine).Dial(ctx, port, name, resume)
		})
	}()
	_ = here.SetDeadline(time.Now().Add(15 * time.Second))
	if _, err := io.WriteString(here, "hello"); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 5)
	if _, err := io.ReadFull(here, got); err != nil || string(got) != "hello" {
		t.Fatalf("%q, %v", got, err)
	}

	refused := func(what, id, why string) {
		t.Helper()
		var no *forward.RefusedError
		if _, err := cl.ForwardJob(id).Dial(ctx, port, strings.Repeat("a", 32), false); !errors.As(err, &no) || !strings.Contains(err.Error(), why) {
			t.Errorf("%s: dial: %v", what, err)
		}
	}
	refused("the coordinator's job", coords, "only the machine that submitted")
	refused("a job that shares another machine's run", shares, "only the machine that submitted")
	refused("a container job", boxed, "container")
	refused("a job that ended", over, "ended")
	refused("no job", "20261203-101500-0000000f", "no job")
	if _, err := cl.ForwardJob(coords).Status(ctx); err == nil || !strings.Contains(err.Error(), "only the machine that submitted") {
		t.Errorf("another's ports: %v", err)
	}
	if st, err := cl.ForwardJob(over).Status(ctx); err != nil || !st.Over {
		t.Errorf("ended: %+v, %v", st, err)
	}

	// While the worker is away the job isn't lost, and asking again helps.
	drop()
	for c.hub.Connected("builder") {
		time.Sleep(10 * time.Millisecond)
	}
	var no *forward.RefusedError
	if _, err := cl.ForwardJob(mine).Dial(ctx, port, strings.Repeat("a", 32), false); err == nil || errors.As(err, &no) {
		t.Errorf("worker away: %v", err)
	}
	if st, err := cl.ForwardJob(mine).Status(ctx); err != nil || st.Running || st.Over {
		t.Errorf("worker away: %+v, %v", st, err)
	}
}
