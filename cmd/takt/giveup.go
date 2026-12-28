package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"takt.now/takt/internal/coord"
	"takt.now/takt/internal/model"
)

// How takt run ends when it stops waiting for its job. A job that may run
// only once (--rerun before-start or never) is never left behind in the
// queue: its caller reads exit 75 as "not run" and may run it again.

// giveUpWait bounds how long takt run asks a coordinator that doesn't
// answer whether the job it gives up on had started.
const giveUpWait = 30 * time.Second

// exitTerminated is the shell's own code for a command ended by SIGTERM.
const exitTerminated = 143

// giveUp takes job id, which waits for why, out of the queue. It reports
// false when the job is on a machine or over, for its caller to follow, and
// ends the command when nobody can say.
func giveUp(stateDir, id, why string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), giveUpWait)
	defer cancel()
	outcome, err := coord.NewClient(stateDir).Withdraw(ctx, id, false)
	switch {
	case err != nil:
		exitUnknown(id, err.Error())
	case outcome == coord.WithdrawnNow:
		fmt.Fprintf(os.Stderr, "takt: only a person can end %s's wait: %s\n"+
			"takt: took it out of the queue (exit %d). It never started and never will, so you can run it another way.\n", id, why, exitNeedsPerson)
		return true
	}
	return false
}

// cancelQueued takes job id out of the queue, or says why it left it
// alone. The coordinator decides that in one step with placing the job.
func cancelQueued(ctx context.Context, client *coord.Client, id string) (left string, err error) {
	outcome, err := client.Withdraw(ctx, id, false)
	switch {
	case err != nil && ctx.Err() != nil:
		return "", wrapped{error: noAnswerError{msg: "no coordinator answered, so " + id + " may still run, or may be out of the queue. Ask again."}, detail: err}
	case err != nil:
		return "", jobErr(id, err)
	case outcome == coord.WithdrawnNow:
		return "", nil
	case outcome == coord.WithdrawEnded:
		return "it was over already", nil
	}
	return "a machine has it already", nil
}

// exitUnknown ends the command when job id may have started, or still may.
func exitUnknown(id, why string) {
	fmt.Fprintf(os.Stderr, "takt: %s may have started, or may still run (exit %d): %s. See takt wait %s before you run it again.\n", id, model.ExitJobInterrupted, why, id)
	os.Exit(model.ExitJobInterrupted)
}

// stopSignals are Ctrl+C and SIGTERM, caught from before a job is submitted.
type stopSignals struct {
	ch     chan os.Signal
	caught os.Signal // during the submit
}

func catchStopSignals() *stopSignals {
	s := &stopSignals{ch: make(chan os.Signal, 2)}
	signal.Notify(s.ch, os.Interrupt, syscall.SIGTERM)
	return s
}

// duringSubmit gives a submit that is on its way when a signal comes a
// moment to say which job it made. done ends the watch.
func (s *stopSignals) duringSubmit() (ctx context.Context, done func()) {
	ctx, cancel := context.WithCancel(context.Background())
	over, watched := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(watched)
		select {
		case <-over:
			return
		case s.caught = <-s.ch:
		}
		select {
		case <-over:
		case <-time.After(5 * time.Second):
			cancel()
		}
	}()
	return ctx, func() {
		close(over)
		<-watched
	}
}

// exitIfCaught ends the command if it was told to while nothing got queued,
// and leaves the signals to whatever it does instead.
func (s *stopSignals) exitIfCaught() {
	if s == nil {
		return
	}
	signal.Stop(s.ch)
	if s.caught != nil {
		os.Exit(signalExit(s.caught))
	}
}

func signalExit(sig os.Signal) int {
	if sig == os.Interrupt {
		return exitInterrupted
	}
	return exitTerminated
}

// cancelOnSignal stops job j, until stop is called, when someone presses
// Ctrl+C in the takt run that waits for it, telling the coordinator so:
// takt status then says "you stopped it (Ctrl+C)", not that the run
// ended. takt run exits 130. Without it the job ended all the same, once
// the coordinator saw the process gone.
//
// For a job that may run only once it does so on SIGTERM too, and says
// whether the job had started. sigs are the signals caught so far.
func cancelOnSignal(stateDir string, j model.Job, sigs *stopSignals) (stop func()) {
	once := j.RunsOnce()
	if sigs == nil {
		sigs = catchStopSignals()
	}
	if !once {
		// SIGTERM ends the command by itself.
		if sigs.caught == syscall.SIGTERM {
			os.Exit(exitTerminated)
		}
		signal.Reset(syscall.SIGTERM)
	}
	end, handled := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(handled)
		sig := sigs.caught
		if sig == nil {
			select {
			case <-end:
				return
			case sig = <-sigs.ch:
			}
		}
		if once {
			stopOnce(stateDir, j.ID, sig)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := coord.NewClient(stateDir).CancelInterrupted(ctx, j.ID)
		cancel()
		if err == nil {
			fmt.Fprintf(os.Stderr, "\ntakt: stopped %s (Ctrl+C)\n", j.ID)
		}
		os.Exit(exitInterrupted)
	}()
	return func() {
		if !once {
			signal.Stop(sigs.ch)
		}
		close(end)
		<-handled // a signal that came first decides the exit
		if once {
			// Its result is still on the way here: a signal must not end
			// the command without a word about the job.
			go func() {
				sig := <-sigs.ch
				sayOver(j.ID)
				os.Exit(signalExit(sig))
			}()
		}
	}
}

func sayOver(id string) {
	fmt.Fprintf(os.Stderr, "\ntakt: %s was over already: takt wait %s has its result\n", id, id)
}

// stopOnce stops a job that may run only once, says what became of it, and
// ends the command.
func stopOnce(stateDir, id string, sig os.Signal) {
	ctx, cancel := context.WithTimeout(context.Background(), giveUpWait)
	defer cancel()
	outcome, err := coord.NewClient(stateDir).Withdraw(ctx, id, true)
	switch {
	case err != nil:
		exitUnknown(id, err.Error())
	case outcome == coord.WithdrawnNow:
		fmt.Fprintf(os.Stderr, "\ntakt: stopped %s. It never started and never will\n", id)
	case outcome == coord.WithdrawStarted:
		fmt.Fprintf(os.Stderr, "\ntakt: stopped %s. It had started\n", id)
	case outcome == coord.WithdrawEnded:
		sayOver(id)
	default:
		exitUnknown(id, "it was stopped, and its machine can't say whether it had started")
	}
	os.Exit(signalExit(sig))
}
