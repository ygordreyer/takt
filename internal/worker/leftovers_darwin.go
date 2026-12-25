package worker

import (
	"bytes"
	"encoding/binary"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// adopts: macOS hands a process whose parent ended to launchd, never to the
// runner. Its parent's number stays readable (uniqIDs), which does instead.
const adopts = false

func adoptOrphans() {}

func collect(int) {}

func markedOther(int, string) bool { return false }

// Calls and flavors of proc_info(2), which libproc wraps (sys/proc_info.h).
const (
	procCallListPIDs = 1
	procCallPIDInfo  = 2
	procPPIDOnly     = 6
	procUniqIDInfo   = 17
	procStatZombie   = 5 // SZOMB
)

// uniqIDs returns the number pid holds since it was forked, which no other
// process gets until a restart, and that of the process that forked it,
// which stays when that one ends. It works for a zombie too.
func uniqIDs(pid int) (own, parent uint64) {
	var info struct { // struct proc_uniqidentifierinfo
		UUID        [16]byte
		Own, Parent uint64
		IDVersion   int32
		_           uint32
		_, _        uint64
	}
	_, _, errno := syscall.Syscall6(unix.SYS_PROC_INFO, procCallPIDInfo, uintptr(pid), procUniqIDInfo, 1,
		uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info))
	if errno != 0 {
		return 0, 0
	}
	return info.Own, info.Parent
}

func procOf(k *unix.KinfoProc) liveProc {
	pid := int(k.Proc.P_pid)
	own, parent := uniqIDs(pid)
	return liveProc{
		procID: procID{pid: pid, start: k.Proc.P_starttime.Sec*1e6 + int64(k.Proc.P_starttime.Usec), uniq: own},
		ppid:   int(k.Eproc.Ppid), pgid: int(k.Eproc.Pgid), uid: int(k.Eproc.Ucred.Uid),
		parent: parent, ended: k.Proc.P_stat == procStatZombie,
	}
}

func readProcs() map[int]liveProc {
	all, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil
	}
	out := make(map[int]liveProc, len(all))
	for i := range all {
		p := procOf(&all[i])
		out[p.pid] = p
	}
	return out
}

func readProc(pid int) (liveProc, bool) {
	k, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(k.Proc.P_pid) != pid {
		return liveProc{}, false
	}
	return procOf(k), true
}

func sessionOf(pid int) (int, bool) {
	sid, err := unix.Getsid(pid)
	return sid, err == nil
}

// hasMark says whether pid's environment holds the job's mark. It compares
// whole entries, keeps none, and wipes what the system handed it. The
// arguments, which anyone may write anything in, are skipped.
func hasMark(pid int, mark string) bool {
	raw, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return false // another user's
	}
	defer clear(raw)
	if len(raw) < 4 {
		return false
	}
	args := int(binary.LittleEndian.Uint32(raw))
	rest := raw[4:]
	next := func() ([]byte, bool) {
		i := bytes.IndexByte(rest, 0)
		if i < 0 {
			return nil, false
		}
		entry := rest[:i]
		rest = rest[i+1:]
		return entry, true
	}
	if _, ok := next(); !ok { // the program's path, then padding
		return false
	}
	rest = bytes.TrimLeft(rest, "\x00")
	for range args {
		if _, ok := next(); !ok {
			return false
		}
	}
	want := []byte(jobMarkEnv + "=" + mark)
	for {
		entry, ok := next()
		if !ok || len(entry) == 0 {
			return false
		}
		if bytes.Equal(entry, want) {
			return true
		}
	}
}

// waitExited returns once pid, a child, has ended. It leaves collecting it
// to cmd.Wait.
func waitExited(pid int) {
	const pPID, wExited, wNoWait = 1, 0x4, 0x20
	var info [128]byte // siginfo_t
	for {
		_, _, errno := syscall.Syscall6(syscall.SYS_WAITID, pPID, uintptr(pid), uintptr(unsafe.Pointer(&info)), wExited|wNoWait, 0, 0)
		if errno == syscall.EINTR {
			continue
		}
		// It also returns, unasked, while the process is only paused.
		if p, ok := readProc(pid); errno != 0 || !ok || p.ended {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// childPIDs lists the processes whose parent is pid now.
func childPIDs(pid int) []int {
	var buf [512]int32
	n, _, errno := syscall.Syscall6(unix.SYS_PROC_INFO, procCallListPIDs, procPPIDOnly, uintptr(pid), 0,
		uintptr(unsafe.Pointer(&buf)), unsafe.Sizeof(buf))
	if errno != 0 {
		return nil
	}
	var out []int
	for _, p := range buf[:min(int(n)/4, len(buf))] {
		if p > 0 {
			out = append(out, int(p))
		}
	}
	return out
}

// followEvery is the least time between two rounds of new processes, so a
// build that forks thousands costs little.
const followEvery = 2 * time.Millisecond

// maxFollowed bounds what follow keeps of processes that are over: past it,
// a full look finds what they left, and they are forgotten.
const maxFollowed = 20000

// follow notes each process of the job as it is forked, so a chain of
// parents holds though its links end and hide their environment. An idle
// job costs nothing: the kernel wakes the runner when one forks.
func (j *leftovers) follow() (stop func()) {
	kq, err := unix.Kqueue()
	if err != nil {
		return func() {}
	}
	unix.CloseOnExec(kq)
	const quit = 1
	change := func(ev unix.Kevent_t) error {
		_, err := unix.Kevent(kq, []unix.Kevent_t{ev}, nil, nil)
		return err
	}
	if change(unix.Kevent_t{Ident: quit, Filter: unix.EVFILT_USER, Flags: unix.EV_ADD | unix.EV_CLEAR}) != nil {
		_ = unix.Close(kq)
		return func() {}
	}
	var children func(pid int)
	track := func(pid int) {
		_ = change(unix.Kevent_t{Ident: uint64(pid), Filter: unix.EVFILT_PROC, Flags: unix.EV_ADD | unix.EV_CLEAR, Fflags: unix.NOTE_FORK})
		children(pid) // forked before that
	}
	children = func(pid int) {
		for _, c := range childPIDs(pid) {
			p, ok := readProc(c)
			if !ok || p.uniq == 0 || p.start < j.root.start {
				continue
			}
			j.mu.Lock()
			fresh := !j.uniqs[p.uniq] && j.uniqs[p.parent]
			if fresh {
				j.add(p)
			}
			j.mu.Unlock()
			if fresh {
				track(c)
			}
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		track(j.root.pid)
		events := make([]unix.Kevent_t, 64)
		for {
			n, err := unix.Kevent(kq, nil, events, nil)
			if err == unix.EINTR {
				continue
			}
			if err != nil {
				return
			}
			for _, ev := range events[:n] {
				if ev.Filter == unix.EVFILT_USER {
					return
				}
				children(int(ev.Ident))
			}
			j.forget()
			time.Sleep(followEvery)
		}
	}()
	return func() {
		_ = change(unix.Kevent_t{Ident: quit, Filter: unix.EVFILT_USER, Fflags: unix.NOTE_TRIGGER})
		<-done
		_ = unix.Close(kq)
	}
}

// forget drops the processes that are over once there are many.
func (j *leftovers) forget() {
	j.mu.Lock()
	if len(j.uniqs) < maxFollowed {
		j.mu.Unlock()
		return
	}
	old := make([]uint64, 0, len(j.uniqs))
	for u := range j.uniqs {
		old = append(old, u)
	}
	j.mu.Unlock()
	if _, ok := j.look(false); !ok { // what the old ones left is known now
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	alive := map[uint64]bool{}
	for _, k := range j.known {
		alive[k.uniq] = true
	}
	for _, u := range old {
		if !alive[u] {
			delete(j.uniqs, u)
		}
	}
	j.rewriteRecord()
}
