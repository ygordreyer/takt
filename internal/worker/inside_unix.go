//go:build !windows

package worker

import "os"

// processesAbove lists this process and every one above it.
func processesAbove() []above {
	out := []above{{env: os.Environ()}}
	for pid, n := os.Getppid(), 0; pid > 0 && n < 256; n++ {
		args, env, ppid := readProcess(pid)
		out = append(out, above{args, env})
		if ppid == pid {
			break
		}
		pid = ppid
	}
	return out
}
