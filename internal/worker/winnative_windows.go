package worker

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"takt.now/takt/internal/joblog"
)

// A Windows worker runs a job natively, whether it is a Windows machine
// that joined the fleet or a Windows job's own worker in its VM
// (ephemeral.go): its checkout of the snapshot, the command run by cmd.exe
// exactly as given (`cmd /c` semantics), its output streamed, and its
// memory capped by a Job Object named after the attempt, which also holds
// every process the command starts, so a timeout or a cancel (Stop) ends
// them all; the worker runs above it. The machine stays awake
// while it runs.

func runNativeWindowsJob(ctx context.Context, req ExecRequest, out io.Writer) ExecResult {
	start := time.Now()
	// Windows' own idle timer may sleep the machine (Modern Standby, which
	// Takt can't start itself): never while it works.
	defer keepSystemAwake()()
	if why := tidyBeforeJob(out); why != "" { // a checkout needs room
		return req.withoutRoom(why)
	}
	root, repoRoot, objects, err := checkoutJob("", req, req.RemoteGitURL, true, out)
	if err != nil {
		return ExecResult{ExitCode: 1, InfraError: "git checkout: " + err.Error()}
	}
	req.sandboxObjects = objects
	req.Env = append(req.Env, withEnv(req, root, hostJoin)...)
	dir := repoRoot
	if sub := filepath.Clean(req.WorkSubdir); req.WorkSubdir != "" && !filepath.IsAbs(sub) && !strings.HasPrefix(sub, "..") {
		dir = filepath.Join(repoRoot, sub)
	}
	checkoutSec := time.Since(start).Seconds()
	if missing := req.missingProgram(dir, jobEnv(jobBaseEnv(os.Environ()), req.Env), true); missing != "" {
		return req.withoutProgram(missing, out)
	}
	launch := func() error { return req.launch(ctx) }
	fmt.Fprintf(out, "takt: running on Windows (%s)\n", formatMemCap(req.MemMB))
	runStart := time.Now()
	if req.sandboxHelper != "" {
		if req.PrepareCmd != "" {
			return ExecResult{ExitCode: 1, InfraError: "Windows guest preparation requires a Windows VM"}
		}
		req.WorkDir = dir
		req.Command = cmdExeLine(winCommandLine(req.Command))
		argv := append(append([]string(nil), req.wrapper...), req.sandboxHelper)
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Env = jobBaseEnv(os.Environ())
		cmd.Dir = filepath.Dir(req.sandboxHelper)
		cmd.Stdin = bytes.NewReader(req.sandboxInput(root))
		res := runCappedProcess(ctx, jobObjectName(req.JobID, req.Attempt), cmd, memBoundsOf(req), req.Interactive, launch, out)
		res.CheckoutSec, res.RunSec = checkoutSec, time.Since(runStart).Seconds()
		return res
	}
	prepSec := 0.0
	if req.PrepareCmd != "" {
		// Prepare runs first, as cmd.exe runs it; the job runs only if it passes.
		fmt.Fprintf(out, "takt: preparing: %s\n", req.PrepareCmd)
		pres := runCapped(ctx, req.wrapper, jobObjectName(req.JobID, req.Attempt)+"-prepare", winCommandLine(req.PrepareCmd), dir, req.Env, memBoundsOf(req), req.Interactive, launch, joblog.Apart(out, out))
		if pres.ExitCode != 0 || pres.InfraError != "" {
			if pres.InfraError == "" && pres.FailReason == "" {
				fmt.Fprintln(out, prepareFailedLine(pres.ExitCode))
			}
			pres.CheckoutSec, pres.PrepareSec = checkoutSec, time.Since(runStart).Seconds()
			return pres
		}
		prepSec = time.Since(runStart).Seconds()
	}
	cmdStart := time.Now()
	res := runCapped(ctx, req.wrapper, jobObjectName(req.JobID, req.Attempt), winCommandLine(req.Command), dir, req.Env, memBoundsOf(req), req.Interactive, launch, out)
	res.CheckoutSec, res.PrepareSec, res.RunSec = checkoutSec, prepSec, time.Since(cmdStart).Seconds()
	return res
}

// runCapped runs cmdline under cmd.exe in dir, in a Job Object called name,
// capped at memMB. The job runs at normal priority, its threads free to set
// their own (a test that raises one to above normal must read it back),
// while the worker runs above normal, so a heavy build never starves the
// worker's link. A Job Object priority class held every thread of the job
// to it. In Interactive mode, the job's share of the CPU is weighted low
// instead (CPU rate control), so the person's apps come first without
// touching the job's priorities. A Job Object's cap makes allocations past it fail rather
// than kill the job, which leaves a build failing in odd places (rustc
// aborts with STATUS_STACK_BUFFER_OVERRUN); so the job is stopped the
// moment it reaches the cap, as on Linux, and the coordinator runs it
// again with more.
func runCapped(ctx context.Context, wrapper []string, name, cmdline, dir string, env []string, mem memBounds, interactive bool, launch func() error, out io.Writer) ExecResult {
	prog, line := "cmd.exe", cmdExeLine(cmdline)
	if len(wrapper) > 0 {
		wrapped, err := wrapCmdLine(wrapper, line)
		if err != nil {
			return ExecResult{ExitCode: 1, InfraError: JobWrapperEnv + ": " + err.Error()}
		}
		prog, line = wrapper[0], wrapped
	}
	cmd := exec.Command(prog)
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: line}
	cmd.Dir = dir
	cmd.Env = jobEnv(jobBaseEnv(os.Environ()), env)
	return runCappedProcess(ctx, name, cmd, mem, interactive, launch, out)
}

func runCappedProcess(ctx context.Context, name string, cmd *exec.Cmd, mem memBounds, interactive bool, launch func() error, out io.Writer) ExecResult {
	memMB := mem.limitMB
	jobName, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return ExecResult{ExitCode: 1, InfraError: "job object: " + err.Error()}
	}
	job, err := windows.CreateJobObject(nil, jobName)
	if err != nil {
		return ExecResult{ExitCode: 1, InfraError: "job object: " + err.Error()}
	}
	defer windows.CloseHandle(job)
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if memMB > 0 {
		info.BasicLimitInformation.LimitFlags |= windows.JOB_OBJECT_LIMIT_JOB_MEMORY
		info.JobMemoryLimit = uintptr(memMB) << 20
	}
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		return ExecResult{ExitCode: 1, InfraError: "job object limits: " + err.Error()}
	}
	if interactive {
		// The lowest weight (1 of 9; others run at 5): the job yields the CPU
		// to the person's apps under contention, and uses it all when idle.
		rate := struct{ ControlFlags, Weight uint32 }{cpuRateControlEnable | cpuRateControlWeightBased, 1}
		if _, err := windows.SetInformationJobObject(job, jobObjectCPURateControlInformation, uintptr(unsafe.Pointer(&rate)), uint32(unsafe.Sizeof(rate))); err != nil {
			fmt.Fprintf(out, "takt: couldn't weight the job below this machine's apps (%v); it runs at their weight\n", err)
		}
	}
	capHit := watchMemoryCap(job)

	// Started suspended, so nothing it starts runs before it is in the Job
	// Object, and with no console window: the worker runs hidden.
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags = windows.CREATE_SUSPENDED | windows.CREATE_NO_WINDOW | windows.NORMAL_PRIORITY_CLASS
	w := &lockedWriter{w: joblog.Own(out)}
	out = joblog.WithOwn(out, w)
	cmd.Stdout, cmd.Stderr = w, w
	if err := cmd.Start(); err != nil {
		return ExecResult{ExitCode: 1, InfraError: "start: " + err.Error()}
	}
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
	if err == nil {
		err = windows.AssignProcessToJobObject(job, h)
		windows.CloseHandle(h)
	}
	if err == nil && launch != nil {
		if refused := launch(); refused != nil {
			_ = windows.TerminateJobObject(job, 1)
			_ = cmd.Wait()
			return refusedLaunch(refused)
		}
	}
	if err == nil {
		err = resumeProcess(cmd.Process.Pid)
	}
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return ExecResult{ExitCode: 1, InfraError: "job object: " + err.Error()}
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var waitErr error
	hit, noRoom := false, 0
	stopWatch := make(chan struct{})
	grown := watchGrowth(mem.growth, func() int { return jobCommitMB(job) }, stopWatch)
	defer close(stopWatch)
	select {
	case waitErr = <-done:
	case g := <-grown:
		noRoom = g.usedMB
		mem.growth.say(out, g.usedMB, g.freeMB)
		_ = windows.TerminateJobObject(job, 1)
		waitErr = <-done
	case <-capHit:
		hit = true
		_ = windows.TerminateJobObject(job, 1)
		waitErr = <-done
	case <-ctx.Done():
		_ = windows.TerminateJobObject(job, 1)
		<-done
		return ExecResult{ExitCode: 124, InfraError: "timeout"}
	}
	res := ExecResult{}
	var q windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	if windows.QueryInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&q)), uint32(unsafe.Sizeof(q)), nil) == nil {
		res.PeakMemMB = int(q.PeakJobMemoryUsed >> 20)
	}
	if ee, ok := waitErr.(*exec.ExitError); ok {
		res.ExitCode = ee.ExitCode()
	} else if waitErr != nil {
		res.ExitCode, res.InfraError = 1, waitErr.Error()
	}
	if noRoom > 0 {
		res.OOMKills = 1
		return noRoomResult(res, noRoom)
	}
	if hit {
		// Reported as a kill at the cap, as on Linux: the job is stopped,
		// and the coordinator retries it with more memory.
		if res.ExitCode == 0 {
			res.ExitCode = 1
		}
		settleOOMKills(&res, 1, memMB, out)
	}
	return res
}

// watchMemoryCap reports on the channel when a process of job asks for
// memory past the job's cap (JOB_OBJECT_MSG_JOB_MEMORY_LIMIT, through an
// I/O completion port). It stops watching once the job's handle closes.
func watchMemoryCap(job windows.Handle) <-chan struct{} {
	hit := make(chan struct{})
	port, err := windows.CreateIoCompletionPort(windows.InvalidHandle, 0, 0, 1)
	if err != nil {
		return hit
	}
	assoc := struct {
		CompletionKey  uintptr
		CompletionPort windows.Handle
	}{1, port}
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectAssociateCompletionPortInformation, uintptr(unsafe.Pointer(&assoc)), uint32(unsafe.Sizeof(assoc))); err != nil {
		windows.CloseHandle(port)
		return hit
	}
	const msgJobMemoryLimit, msgActiveProcessZero = 10, 4
	go func() {
		defer windows.CloseHandle(port)
		for {
			var msg uint32
			var key uintptr
			var ov *windows.Overlapped
			if err := windows.GetQueuedCompletionStatus(port, &msg, &key, &ov, windows.INFINITE); err != nil {
				return
			}
			switch msg {
			case msgJobMemoryLimit:
				close(hit)
				return
			case msgActiveProcessZero:
				return
			}
		}
	}()
	return hit
}

// jobEnv is the job's environment: base (jobBaseEnv), with Git for
// Windows' bin folder (bash, sh) on PATH, then the job's variables. A
// PATH or HOME from the submitting machine is left out (its Linux paths
// would break Windows' own). Git's usr\bin stays off: its MSYS perl and
// link shadow the native ones builds need (openssl-src's nmake broke).
func jobEnv(base, env []string) []string {
	out := make([]string, 0, len(base)+len(env))
	for _, kv := range base {
		if k, v, ok := strings.Cut(kv, "="); ok && strings.EqualFold(k, "PATH") {
			if bin := gitBinDir(); bin != "" && !pathHas(v, bin) {
				kv = k + "=" + v + ";" + bin
			}
		}
		out = append(out, kv)
	}
	for _, kv := range env {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || strings.EqualFold(k, "PATH") || strings.EqualFold(k, "HOME") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// gitBinDir is Git for Windows' bin folder (bash.exe, sh.exe), found from
// git on PATH (...\Git\cmd\git.exe) or its usual places, or "".
func gitBinDir() string {
	var dirs []string
	if git, err := exec.LookPath("git"); err == nil {
		dirs = append(dirs, filepath.Join(filepath.Dir(filepath.Dir(git)), "bin"))
	}
	dirs = append(dirs,
		filepath.Join(os.Getenv("ProgramFiles"), "Git", "bin"),
		filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs", "Git", "bin"))
	for _, d := range dirs {
		if _, err := os.Stat(filepath.Join(d, "bash.exe")); err == nil {
			return d
		}
	}
	return ""
}

// Job Object CPU rate control (JOBOBJECT_CPU_RATE_CONTROL_INFORMATION).
const (
	jobObjectCPURateControlInformation = 15
	cpuRateControlEnable               = 0x1
	cpuRateControlWeightBased          = 0x2
)
