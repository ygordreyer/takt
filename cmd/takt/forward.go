package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"strings"

	"takt.now/takt/internal/coord"
	"takt.now/takt/internal/forward"
)

// parseForwards reads the ports of takt run --forward or takt forward.
func parseForwards(sub string, specs []string) []forward.Want {
	var wants []forward.Want
	for _, s := range specs {
		w, err := forward.ParseWant(s)
		if err != nil {
			fatal(usageErr(sub, err.Error()))
		}
		if slices.ContainsFunc(wants, func(o forward.Want) bool { return o.Remote == w.Remote }) {
			fatal(usageErr(sub, fmt.Sprintf("port %d is there twice", w.Remote)))
		}
		wants = append(wants, w)
	}
	return wants
}

func jobsPorts(wants []forward.Want) []int {
	var ports []int
	for _, w := range wants {
		ports = append(ports, w.Remote)
	}
	return ports
}

// hereSource says of a job that runs on this very machine that it does:
// its port may be here already.
type hereSource struct{ forward.Source }

func (s hereSource) Status(ctx context.Context) (forward.Status, error) {
	st, err := s.Source.Status(ctx)
	st.Here = slices.Contains(thisMachineNames(), st.Machine)
	return st, err
}

func sayForward(line string) { fmt.Fprintln(os.Stderr, "takt: "+line) }

// forwardWhile forwards the job's ports until the caller stops it, once the
// job has ended. What goes wrong with it is said and leaves the job alone.
func forwardWhile(stateDir, id string, wants []forward.Want) (stop func()) {
	if len(wants) == 0 {
		return func() {}
	}
	ended, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		if err := forward.Run(context.Background(), hereSource{coord.NewClient(stateDir).ForwardJob(id)}, wants, ended, sayForward); err != nil {
			sayForward("no port is forwarded: " + err.Error())
		}
	}()
	return func() { close(ended); <-done }
}

// runForward is takt forward ID [PORT...].
func runForward(stateDir string, args []string) {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		fatal(usageErr("forward", "give the job's ID"))
	}
	id, client := args[0], coord.NewClient(stateDir)
	wants := parseForwards("forward", args[1:])
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	opened := false
	err := forward.Run(ctx, hereSource{client.ForwardJob(id)}, wants, nil, func(line string) { opened = true; sayForward(line) })
	switch {
	case err != nil:
		fatal(err)
	case ctx.Err() != nil:
	case !opened:
		fatal(errors.New(id + " ended before it listened on a port"))
	default:
		sayForward(id + " ended")
	}
}
