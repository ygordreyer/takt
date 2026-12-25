package worker

import (
	"encoding/binary"
	"strconv"

	"golang.org/x/sys/windows"
)

// sharedBootID is where Windows shows every process the number its loader
// gave this start: BootId in KUSER_SHARED_DATA.
const sharedBootID = 0x7FFE0000 + 0x2C4

// bootID names this start of the machine, or is "" when Windows doesn't
// say. A process id from before a restart may be any program's now, so only
// this tells that a job's runner is gone. The registry has the number too,
// but gets it some time after the start, with jobs running.
func bootID() string {
	var raw [4]byte
	var n uintptr
	if windows.ReadProcessMemory(windows.CurrentProcess(), sharedBootID, &raw[0], 4, &n) != nil || n != 4 {
		return ""
	}
	id := binary.LittleEndian.Uint32(raw[:])
	if id == 0 {
		return ""
	}
	return strconv.FormatUint(uint64(id), 10)
}
