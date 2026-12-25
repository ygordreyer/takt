package worker

import (
	"bytes"
	"encoding/binary"

	"golang.org/x/sys/unix"
)

// readProcess reads a process's arguments and environment, as far as this
// account may see them (macOS hides the environment of its own programs),
// and its parent, 0 when it is gone.
func readProcess(pid int) (args, env []string, ppid int) {
	k, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return nil, nil, 0
	}
	raw, _ := unix.SysctlRaw("kern.procargs2", pid)
	args, env = parseProcArgs(raw)
	return args, env, int(k.Eproc.Ppid)
}

// parseProcArgs takes apart KERN_PROCARGS2: the argument count, the
// program's path, padding, the arguments and the environment.
func parseProcArgs(raw []byte) (args, env []string) {
	if len(raw) < 4 {
		return nil, nil
	}
	argc := int(binary.LittleEndian.Uint32(raw))
	_, rest, _ := bytes.Cut(raw[4:], []byte{0})
	words := bytes.Split(bytes.TrimLeft(rest, "\x00"), []byte{0})
	for i, w := range words {
		if i < argc {
			args = append(args, string(w))
		} else if len(w) > 0 {
			env = append(env, string(w))
		}
	}
	return args, env
}

// attemptsHolding: nothing on a Mac holds a job's processes together.
func attemptsHolding() []string { return nil }
