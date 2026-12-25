package worker

import (
	"encoding/binary"
	"net/netip"
	"unsafe"

	"golang.org/x/sys/windows"

	"takt.now/takt/internal/winjob"
)

var getExtendedTCPTable = windows.NewLazySystemDLL("iphlpapi.dll").NewProc("GetExtendedTcpTable")

// listeners are the listening TCP sockets of this machine.
func listeners() ([]listener, error) {
	v4, err := tcpTable(windows.AF_INET)
	if err != nil {
		return nil, err
	}
	v6, err := tcpTable(windows.AF_INET6)
	if err != nil {
		return nil, err
	}
	return append(parseTCPTable(v4, false), parseTCPTable(v6, true)...), nil
}

func tcpTable(family uintptr) ([]byte, error) {
	const ownerPIDListener = 3 // TCP_TABLE_OWNER_PID_LISTENER
	size := uint32(16 << 10)
	for {
		buf := make([]byte, size)
		r, _, _ := getExtendedTCPTable.Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)), 0, family, ownerPIDListener, 0)
		switch windows.Errno(r) {
		case 0:
			return buf, nil
		case windows.ERROR_INSUFFICIENT_BUFFER:
			size += 4 << 10 // it may grow until the next call
		default:
			return nil, windows.Errno(r)
		}
	}
}

// parseTCPTable reads a MIB_TCPTABLE_OWNER_PID: a count, then rows of
// state, address, port, remote address, remote port, pid; or a
// MIB_TCP6TABLE_OWNER_PID: address, scope, port, remote address, remote
// scope, remote port, state, pid.
func parseTCPTable(buf []byte, v6 bool) []listener {
	size, addrAt, addrLen, portAt, pidAt := 24, 4, 4, 8, 20
	if v6 {
		size, addrAt, addrLen, portAt, pidAt = 56, 0, 16, 20, 52
	}
	if len(buf) < 4 {
		return nil
	}
	var out []listener
	n := int(binary.LittleEndian.Uint32(buf))
	for i, row := 0, buf[4:]; i < n && len(row) >= size; i, row = i+1, row[size:] {
		ip, _ := netip.AddrFromSlice(row[addrAt : addrAt+addrLen])
		out = append(out, listener{
			addr: netip.AddrPortFrom(ip, binary.BigEndian.Uint16(row[portAt:])), // in network order
			pid:  int(binary.LittleEndian.Uint32(row[pidAt:])),
		})
	}
	return out
}

// markJobPIDs sets pids[p] for each process p in the attempt's Job Objects.
func markJobPIDs(_ string, req ExecRequest, pids map[int]bool) {
	const jobObjectQuery = 0x0004
	name := jobObjectName(req.JobID, req.Attempt)
	for _, object := range []string{name, name + "-prepare"} {
		p, err := windows.UTF16PtrFromString(object)
		if err != nil {
			continue
		}
		handle, _, _ := openUsageJob.Call(jobObjectQuery, 0, uintptr(unsafe.Pointer(p)))
		if handle == 0 {
			continue
		}
		list, err := winjob.ProcessIDs(windows.Handle(handle), 64)
		_ = windows.CloseHandle(windows.Handle(handle))
		if err != nil {
			continue
		}
		for _, pid := range list {
			if _, ok := pids[int(pid)]; ok {
				pids[int(pid)] = true
			}
		}
	}
}
