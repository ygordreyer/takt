package worker

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// readProcess reads a process's arguments and environment, as far as this
// account may see them, and its parent, 0 when it is gone. In a container
// the first process has the job's environment.
func readProcess(pid int) (args, env []string, ppid int) {
	dir := filepath.Join("/proc", strconv.Itoa(pid))
	stat, _ := os.ReadFile(filepath.Join(dir, "stat"))
	if i := strings.LastIndexByte(string(stat), ')'); i >= 0 {
		if f := strings.Fields(string(stat[i+1:])); len(f) > 1 {
			ppid, _ = strconv.Atoi(f[1])
		}
	}
	list := func(name string) []string {
		raw, _ := os.ReadFile(filepath.Join(dir, name))
		return strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
	}
	return list("cmdline"), list("environ"), ppid
}

// attemptsHolding names the attempts whose systemd scope this process is in.
func attemptsHolding() []string {
	raw, _ := os.ReadFile("/proc/self/cgroup")
	return attemptScopes(string(raw))
}

func attemptScopes(cgroup string) []string {
	var out []string
	for _, part := range strings.FieldsFunc(cgroup, func(r rune) bool { return r == '/' || r == '\n' }) {
		if unit, ok := strings.CutSuffix(part, ".scope"); ok {
			if key, ok := strings.CutPrefix(unit, "takt-"); ok {
				out = append(out, key)
			}
		}
	}
	return out
}
