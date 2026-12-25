//go:build !windows

package program

import (
	"errors"
	"syscall"
)

func notDir(err error) bool { return errors.Is(err, syscall.ENOTDIR) }
