package coord

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strconv"
	"strings"
	"time"

	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

// remote is how the coordinator reaches one worker machine: calls over the
// link its worker dialed in on. A machine that isn't connected answers
// every call with link.ErrNotConnected.
type remote struct {
	hub  *link.Hub
	name string
	job  *jobLabels // of the job the calls are for (remoteForJob)
}

func (c *Coordinator) remoteFor(m model.Machine) remote {
	return remote{hub: c.hub, name: m.Name}
}

// remoteForJob is remoteFor for calls that bring something of j to m: the
// worker checks j's labels on each.
func (c *Coordinator) remoteForJob(m model.Machine, j model.Job) remote {
	return remote{hub: c.hub, name: m.Name, job: c.jobLabels(m, j.Labels)}
}

// jobLabels are a job's labels for a machine that checks them, or must.
type jobLabels struct{ labels []string }

func (c *Coordinator) jobLabels(m model.Machine, labels []string) *jobLabels {
	if cur, ok, _ := c.store.GetMachine(m.Name); ok {
		m = cur
	}
	if !m.ChecksLabels && len(m.AcceptLabels) == 0 {
		return nil // a worker from before labels, which takes every job
	}
	return &jobLabels{labels}
}

// call is a call that brings something of the job.
func (l *jobLabels) call(args ...string) []string {
	if l == nil {
		return args
	}
	return worker.LabelledCall(l.labels, args...)
}

// Probe reads the machine's specs and live numbers; fresh detects its power
// settings again instead of reusing a recent reading.
func (r remote) Probe(ctx context.Context, fresh bool, seatLocks ...string) (model.Machine, error) {
	args := []string{"probe"}
	if fresh {
		args = append(args, "fresh")
	}
	args = append(args, worker.SeatLockArgs(seatLocks)...)
	var m model.Machine
	if err := r.hub.Call(ctx, r.name, args, nil, nil, &m); err != nil {
		return model.Machine{}, err
	}
	return m, nil
}

func (r remote) StartDetachedJob(ctx context.Context, req worker.ExecRequest) error {
	body, _ := json.Marshal(req)
	return r.hub.Call(ctx, r.name, r.job.call("start"), bytes.NewReader(body), nil, nil)
}

// StartAsking is StartDetachedJob for a start whose command waits for
// Permit.
func (r remote) StartAsking(ctx context.Context, req worker.ExecRequest) error {
	body, _ := json.Marshal(req)
	return r.hub.Call(ctx, r.name, r.job.call("start-asking"), bytes.NewReader(body), nil, nil)
}

// StartPhase says how far an attempt's start is, once it left seen or
// after a while.
func (r remote) StartPhase(ctx context.Context, jobID string, attempt int, seen string) (string, error) {
	var res worker.StartPhase
	err := r.hub.Call(ctx, r.name, []string{"start-state", jobID, strconv.Itoa(attempt), seen}, nil, nil, &res)
	return res.Phase, err
}

// Permit lets an attempt's command start.
func (r remote) Permit(ctx context.Context, jobID string, attempt int) error {
	return r.hub.Call(ctx, r.name, []string{"permit", jobID, strconv.Itoa(attempt)}, nil, nil, nil)
}

// Tools says which of the programs names a job on the machine would find.
func (r remote) Tools(ctx context.Context, names []string) (map[string]bool, error) {
	var found map[string]bool
	err := r.hub.Call(ctx, r.name, append([]string{"tools"}, names...), nil, nil, &found)
	return found, err
}

// AttachJob streams an attempt's log from offset to out until it ends, and
// returns its result.
func (r remote) AttachJob(ctx context.Context, jobID string, attempt int, offset int64, out io.Writer) worker.ExecResult {
	var res worker.ExecResult
	args := []string{"attach", jobID, strconv.Itoa(attempt), strconv.FormatInt(offset, 10)}
	if err := r.hub.Call(ctx, r.name, args, nil, out, &res); err != nil {
		return worker.ExecResult{ExitCode: 1, InfraError: "link: " + err.Error()}
	}
	return res
}

func (r remote) StopJob(ctx context.Context, jobID string) (worker.StopResult, error) {
	var res worker.StopResult
	err := r.hub.Call(ctx, r.name, []string{"stop", jobID}, nil, nil, &res)
	if err != nil && strings.HasSuffix(err.Error(), ": no result") {
		err = nil // a worker from before StopResult: it stopped the job
	}
	return res, err
}

// RevokeLaunch takes an attempt's launch permission back from the worker,
// or learns that it was used. A worker from before the call refuses it.
func (r remote) RevokeLaunch(ctx context.Context, jobID string, attempt int) (worker.RevokeResult, error) {
	var res worker.RevokeResult
	err := r.hub.Call(ctx, r.name, []string{"revoke", jobID, strconv.Itoa(attempt)}, nil, nil, &res)
	return res, err
}

func (r remote) ReapJobs(ctx context.Context, keep, running []string, grace time.Duration, owner string) (worker.ReapResult, error) {
	body, _ := json.Marshal(worker.ReapRequest{Keep: keep, Running: running, GraceSec: int(grace.Seconds()), Owner: owner})
	var res worker.ReapResult
	err := r.hub.Call(ctx, r.name, []string{"reap"}, bytes.NewReader(body), nil, &res)
	return res, err
}

// LetGo tells the worker that nothing of a job's attempt is wanted any more.
func (r remote) LetGo(ctx context.Context, jobID string, attempt int) error {
	return r.hub.Call(ctx, r.name, []string{"let-go", jobID, strconv.Itoa(attempt)}, nil, nil, nil)
}

// ReceiveBundle fetches a snapshot bundle into the worker's mirror of repoID.
func (r remote) ReceiveBundle(ctx context.Context, repoID string, bundle io.Reader) error {
	return r.hub.Call(ctx, r.name, r.job.call("receive-bundle", repoID), bundle, nil, nil)
}

// MirrorHaves lists the newest snapshots the worker's mirror of repoID has.
// A worker from before the call refuses it.
func (r remote) MirrorHaves(ctx context.Context, repoID string) ([]string, error) {
	var haves []string
	err := r.hub.Call(ctx, r.name, r.job.call("mirror-haves", repoID), nil, nil, &haves)
	return haves, err
}

// ReceiveSnapshot fetches bundle (which may be empty) into the worker's
// mirror of repoID and points each ref=sha of refs at its commit.
func (r remote) ReceiveSnapshot(ctx context.Context, repoID string, refs []string, bundle io.Reader) error {
	return r.hub.Call(ctx, r.name, r.job.call(append([]string{"receive-snapshot", repoID}, refs...)...), bundle, nil, nil)
}

// CollectArtifacts returns a gzipped tar of the files matching patterns in
// job jobID's checkout of repoID on the worker, or in workDir for a job
// that ran in place.
func (r remote) CollectArtifacts(ctx context.Context, repoID, jobID, workDir string, patterns []string) ([]byte, error) {
	var out bytes.Buffer
	err := r.hub.Call(ctx, r.name, append([]string{"collect-artifacts", repoID, jobID, workDir}, patterns...), nil, &out, nil)
	return out.Bytes(), err
}
