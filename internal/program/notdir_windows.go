package program

import (
	"errors"

	"golang.org/x/sys/windows"
)

// notDir: a search path often names drives and folders that are gone, or
// that no file name can name.
func notDir(err error) bool {
	return errors.Is(err, windows.ERROR_INVALID_NAME) || errors.Is(err, windows.ERROR_BAD_PATHNAME) || errors.Is(err, windows.ERROR_NOT_READY)
}
