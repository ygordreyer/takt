//go:build !windows

package worker

import "maps"

// markJobPIDs sets pids[p] for each process p of the attempt: what its
// runner started, however deep, the groups those lead, and a daemon that
// left both but still has the job's id in its environment.
func markJobPIDs(dir string, req ExecRequest, pids map[int]bool) {
	procs := listProcs()
	in := map[int]bool{}
	if runner := liveRunnerPID(dir, procs); runner > 0 {
		for _, p := range descendants(procs, runner) {
			in[p.pid] = true
		}
	}
	var rest []int
	for pid := range maps.Clone(pids) {
		if in[pid] || in[procs[pid].pgid] {
			pids[pid] = true
		} else {
			rest = append(rest, pid)
		}
	}
	for _, pid := range withEnviron(rest, "TAKT_JOB_ID="+sanitizeUnit(req.JobID)) {
		pids[pid] = true
	}
}
