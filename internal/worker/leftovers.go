package worker

import (
	"os"
	"path/filepath"
)

// leftWordsFile holds what stopping an attempt had to end besides its
// process tree, for the job's log.
const leftWordsFile = "stopped"

// StopResult answers stop. A worker from before it answers nothing.
type StopResult struct {
	// Left is the line for the job's log about processes the job had left
	// behind; "" when it had left none.
	Left string `json:"left,omitempty"`
}

// stopResult is what stopping a job's attempts found.
func stopResult(jobID string) StopResult {
	var res StopResult
	for _, dir := range jobRuntimeDirs(sanitizeUnit(jobID), -1) {
		path := filepath.Join(dir, leftWordsFile)
		if raw, err := os.ReadFile(path); err == nil {
			res.Left = string(raw)
			_ = os.Remove(path) // said once
		}
	}
	return res
}
