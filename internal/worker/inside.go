package worker

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

var attemptKeyRe = regexp.MustCompile(`^([A-Za-z0-9_-]+)-r[0-9]+$`)

// InsideJobs names the Takt jobs this process runs in, none outside one. It
// goes by the environment of this process and of those above it, and by the
// job runner among them, so a script that clears TAKT_JOB_ID or sets
// another is still found. The coordinator gives a job submitted here the
// labels of all of them.
func InsideJobs() []string {
	var ids []string
	add := func(id string) {
		if id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	for _, p := range processesAbove() {
		add(jobOfRunner(p.args))
		for _, kv := range p.env {
			if id, ok := strings.CutPrefix(kv, "TAKT_JOB_ID="); ok {
				add(id)
			}
		}
	}
	for _, key := range attemptsHolding() {
		add(jobOfAttempt(key))
	}
	return ids
}

// above is a process: this one, or one above it.
type above struct{ args, env []string }

// jobOfRunner is the job args runs, when they are a job runner's.
func jobOfRunner(args []string) string {
	if len(args) != 4 || args[1] != "worker" || args[2] != "run-detached" {
		return ""
	}
	return jobOfAttempt(filepath.Base(args[3]))
}

func jobOfAttempt(key string) string {
	if m := attemptKeyRe.FindStringSubmatch(key); m != nil {
		return m[1]
	}
	return ""
}
