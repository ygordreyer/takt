//go:build !windows

package worker

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"takt.now/takt/internal/joblog"
)

// macOS jobs run like GitHub's hosted Mac runners: each in a fresh VM cloned
// from an image that has Xcode, deleted afterwards. The job's checkout is
// shared into the VM, so its results and artifacts land where the worker
// reads them. Apple allows two macOS VMs per Mac at a time.

// One image serves every macOS guest, including Xcode and simulators.
const MacOSXcodeImage = "ghcr.io/cirruslabs/macos-tahoe-xcode:latest"

// MaxMacVMs is how many macOS VMs Apple's licence lets one Mac run at once.
const MaxMacVMs = 2

func macVMReady() bool {
	return runtime.GOOS == "darwin" && tartHas(tartList("oci"), MacOSXcodeImage)
}

// macVMBootLimit is how long a macOS VM may take to boot, and how often
// Takt asks whether it has; tests shorten them.
var (
	macVMBootLimit = 5 * time.Minute
	macVMBootPoll  = 2 * time.Second
)

// runInMacVM runs a job's prepare step and command in a fresh macOS VM.
// A VM that doesn't come up (it never boots, or Tart loses it while it
// does) is replaced once by a fresh one before the job is lost: three
// checks were lost to VMs that never booted, and each passed on its rerun.
func runInMacVM(ctx context.Context, req ExecRequest, checkout string, out io.Writer) ExecResult {
	vm := "takt-" + AttemptKey(req.JobID, req.Attempt)
	start := time.Now()
	image := MacOSXcodeImage
	markUsed(tartUseMarker(cacheRoot(), image))
	cpus, mem := req.Cores, req.MemMB
	if cpus < 2 {
		cpus = 2
	}
	if mem < 4096 {
		mem = 4096
	}
	fmt.Fprintf(out, "takt: starting a macOS VM from %s\n", image)
	var booted *macVMRun
	for try := 1; ; try++ {
		// A stale probe or disk cleanup can remove the image before dispatch.
		// Never ask Tart to clone a missing remote image, even on retry.
		if !tartHas(tartList("oci"), image) {
			return ExecResult{ExitCode: 1, InfraError: "macOS VM image with Xcode is unavailable locally. Check takt capabilities before retrying"}
		}
		r, err := bootMacVM(ctx, vm, image, checkout, cpus, mem)
		if err == nil {
			booted = r
			break
		}
		r.stop()
		if ctx.Err() != nil {
			return ExecResult{ExitCode: 124, InfraError: "timeout"}
		}
		if try == 2 {
			return ExecResult{ExitCode: 1, InfraError: "macOS VM: " + err.Error() + ", on a fresh VM too"}
		}
		fmt.Fprintf(out, "takt: the macOS VM didn't come up (%v); trying once more on a fresh VM\n", err)
	}
	defer booted.stop()
	prepSec := time.Since(start).Seconds()
	fmt.Fprintf(out, "takt: running in a macOS VM (%d cores, %s)\n", cpus, formatMemCap(mem))

	dir := macVMShare
	if rel, err := filepath.Rel(checkout, req.WorkDir); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
		dir = macVMShare + "/" + filepath.ToSlash(rel)
	}
	script := macVMScript(req.Env, dir, req.PrepareCmd, req.Command)
	if err := req.launch(ctx); err != nil {
		return refusedLaunch(err)
	}
	// The script goes on stdin so secrets never show in a process list.
	ex := exec.CommandContext(ctx, tartBin(), "exec", "-i", booted.name, "/bin/bash", "-l", "-s")
	ex.Stdin = strings.NewReader(script)
	ex.Stdout = joblog.Own(out)
	ex.Stderr = joblog.Own(out)
	err := ex.Run()
	res := ExecResult{PrepareSec: prepSec}
	if ctx.Err() == context.DeadlineExceeded {
		return ExecResult{ExitCode: 124, InfraError: "timeout", PrepareSec: prepSec}
	}
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			res.ExitCode = ee.ExitCode()
			return res
		}
		res.ExitCode = 1
		res.InfraError = "macOS VM: " + err.Error()
	}
	return res
}

// macVMRun is a job's macOS VM, from its clone until it is deleted.
type macVMRun struct {
	name    string
	run     *exec.Cmd     // tart run, once started
	exited  chan struct{} // closed when tart run has exited
	console bytes.Buffer  // what tart run said, read once it has exited
}

// bootMacVM clones image into a VM named vm, sizes it, starts it with the
// checkout shared, and waits until it answers. The VM it returns is to be
// stopped (stop) whether it booted or not.
func bootMacVM(ctx context.Context, vm, image, checkout string, cpus, mem int) (*macVMRun, error) {
	r := &macVMRun{name: vm}
	_, _ = tart(context.Background(), "delete", vm) // left by an earlier try
	if _, err := tart(ctx, "clone", image, vm); err != nil {
		return r, err
	}
	if _, err := tart(ctx, "set", vm, "--cpu", fmt.Sprint(cpus), "--memory", fmt.Sprint(mem)); err != nil {
		return r, err
	}
	run := exec.Command(tartBin(), "run", "--no-graphics", "--dir=work:"+checkout, vm)
	run.Stdout, run.Stderr = &r.console, &r.console
	if err := run.Start(); err != nil {
		return r, err
	}
	r.run, r.exited = run, make(chan struct{})
	go func() { _ = run.Wait(); close(r.exited) }()
	deadline := time.Now().Add(macVMBootLimit)
	for {
		ectx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, err := tart(ectx, "exec", vm, "true")
		cancel()
		if err == nil {
			return r, nil
		}
		if ctx.Err() != nil {
			return r, ctx.Err()
		}
		select {
		case <-r.exited:
			why := lastLines(r.console.String(), 2)
			if why == "" {
				why = run.ProcessState.String()
			}
			return r, fmt.Errorf("tart run ended before it booted: %s", why)
		default:
		}
		if time.Now().After(deadline) {
			return r, fmt.Errorf("it didn't boot within %s: %v", macVMBootLimit, err)
		}
		time.Sleep(macVMBootPoll)
	}
}

// stop shuts the VM down and deletes it.
func (r *macVMRun) stop() {
	if r.run != nil {
		_ = r.run.Process.Signal(os.Interrupt)
		select {
		case <-r.exited:
		case <-time.After(30 * time.Second):
			_ = r.run.Process.Kill()
			<-r.exited
		}
	}
	dctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	_, _ = tart(dctx, "stop", r.name)
	_, _ = tart(dctx, "delete", r.name)
}

// macVMScript is what bash runs in a job's macOS VM: its environment, its
// directory, then prepare and the command (posixPrepared).
func macVMScript(env []string, dir, prepare, command string) string {
	var script strings.Builder
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && validEnvName(k) {
			fmt.Fprintf(&script, "export %s=%s\n", k, shellQuote(v))
		}
	}
	fmt.Fprintf(&script, "cd %s || exit 1\n", shellQuote(dir))
	if prepare != "" {
		fmt.Fprintf(&script, "printf '%s%%s\\n%s' %s\n", shellMark(joblog.PrepareStart), shellMark(joblog.PrepareEnd), shellQuote("takt: preparing: "+prepare))
	}
	script.WriteString(posixPrepared(prepare, command) + "\n")
	return script.String()
}

// ReapMacVMs deletes macOS job VMs of jobs reapable accepts: ones the
// coordinator no longer runs (a cancelled job's VM). Tests set it to nil.
var ReapMacVMs = func(reapable func(job string) bool) {
	if runtime.GOOS != "darwin" || tartBin() == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	for name := range tartList("local") {
		rest, ok := strings.CutPrefix(name, "takt-")
		if !ok {
			continue
		}
		if job, _, ok := splitAttemptKey(rest); !ok || !reapable(job) {
			continue
		}
		_, _ = tart(ctx, "stop", name)
		_, _ = tart(ctx, "delete", name)
	}
}
