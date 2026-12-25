package worker

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"takt.now/takt/internal/model"
)

// JobWrapperEnv, in the worker's environment, is a program and its first
// arguments that every process of a job starts through: Takt runs
// <wrapper> <the job's own command line>. The wrapper must run that command
// as its child or in its own place, and end with its exit code. Stop
// signals go to the job's whole process group (its Job Object on Windows),
// the wrapper included.
const JobWrapperEnv = "TAKT_JOB_WRAPPER"

// jobWrapper is the configured wrapper, its program resolved to a full
// path; nil without one. A wrapper that can't be used is an error, never
// nil: a job must not run bare on a machine that says to wrap it.
func jobWrapper() ([]string, error) {
	raw := strings.TrimSpace(os.Getenv(JobWrapperEnv))
	if raw == "" {
		return nil, nil
	}
	argv, err := wrapperWords(raw, runtime.GOOS == "windows")
	if err != nil {
		return nil, fmt.Errorf("%s: %w", JobWrapperEnv, err)
	}
	prog, err := exec.LookPath(argv[0])
	if err == nil {
		prog, err = filepath.Abs(prog)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", JobWrapperEnv, err)
	}
	if ext := strings.ToLower(filepath.Ext(prog)); runtime.GOOS == "windows" && (ext == ".cmd" || ext == ".bat") {
		return nil, fmt.Errorf("%s: %s is a batch file, which can't pass a command line on as it is; use a program", JobWrapperEnv, prog)
	}
	argv[0] = prog
	return argv, nil
}

// wrapperWords splits the setting into arguments: a JSON array of strings,
// or words separated by blanks, with single or double quotes around what
// holds blanks. A backslash escapes the next character outside single
// quotes, but on Windows it is a path separator and stands for itself.
func wrapperWords(s string, windows bool) ([]string, error) {
	var words []string
	if strings.HasPrefix(s, "[") {
		if err := json.Unmarshal([]byte(s), &words); err != nil {
			return nil, fmt.Errorf("not a JSON array of strings: %w", err)
		}
	} else {
		var cur strings.Builder
		var quote rune
		inWord, escaped := false, false
		for _, c := range s {
			switch {
			case escaped:
				cur.WriteRune(c)
				escaped = false
			case c == '\\' && !windows && quote != '\'':
				escaped, inWord = true, true
			case quote != 0:
				if c == quote {
					quote = 0
				} else {
					cur.WriteRune(c)
				}
			case c == '"' || c == '\'':
				quote, inWord = c, true
			case c == ' ' || c == '\t' || c == '\n' || c == '\r':
				if inWord {
					words = append(words, cur.String())
					cur.Reset()
					inWord = false
				}
			default:
				cur.WriteRune(c)
				inWord = true
			}
		}
		if quote != 0 || escaped {
			return nil, errors.New("a quote or backslash is left open")
		}
		if inWord {
			words = append(words, cur.String())
		}
	}
	if len(words) == 0 || words[0] == "" {
		return nil, errors.New("names no program")
	}
	for _, w := range words {
		if strings.ContainsRune(w, 0) {
			return nil, errors.New("holds a NUL character")
		}
	}
	return words, nil
}

// wrapperRefusal is why req can't run on a machine with a job wrapper: a
// container's processes are Docker's children, and a VM's are in the VM,
// so neither starts through the wrapper.
func wrapperRefusal(req ExecRequest) string {
	needs := model.Needs{Features: req.Features}
	vm := req.SnapshotRef != "" && req.RepoID != "" && !needs.LinuxHost() &&
		((runtime.GOOS == "darwin" && !req.NativeMac) || inWindowsVM(req) || (runtime.GOOS != "windows" && needs.Windows()))
	if req.Container != nil || vm {
		return "this machine runs every job through " + JobWrapperEnv + ", which a container or VM job can't start through"
	}
	return ""
}

// wrappedFeatures is features without the ones a machine with a job wrapper
// can't offer: its containers and VMs.
func wrappedFeatures(features []string) []string {
	var out []string
	for _, f := range features {
		switch f {
		case "docker", "linux-vm", "kvm", "macos-vm", "macos-vm-xcode", "windows-vm", model.WindowsSetupFeature:
			continue
		case "windows":
			if runtime.GOOS != "windows" {
				continue // its VMs were what offered it
			}
		case "linux":
			if runtime.GOOS != "linux" {
				continue
			}
		}
		out = append(out, f)
	}
	return out
}

// wrapperReadiness is what the machine's card says of a wrapper it can't use.
func wrapperReadiness() (model.ReadyItem, bool) {
	if _, err := jobWrapper(); err != nil {
		return model.ReadyItem{What: "job wrapper", Detail: err.Error() + ". No job runs here until it works", Fix: "fix " + JobWrapperEnv + " in the worker's environment, then restart the worker", Blocking: true}, true
	}
	return model.ReadyItem{}, false
}

// withoutWrapper is env without the wrapper setting: it is the machine's,
// not the job's.
func withoutWrapper(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if k, _, _ := strings.Cut(kv, "="); !strings.EqualFold(k, JobWrapperEnv) {
			out = append(out, kv)
		}
	}
	return out
}
