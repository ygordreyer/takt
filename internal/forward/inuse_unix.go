//go:build !windows

package forward

import "syscall"

const addrInUse = syscall.EADDRINUSE
