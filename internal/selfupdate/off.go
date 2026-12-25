package selfupdate

import (
	"errors"
	"fmt"
	"os"
	"strconv"
)

// OffEnv, when true, keeps this machine on the build a person put here:
// Takt downloads no build, asks no package manager, and replaces no program
// of its own, whatever its role. A version mismatch is reported instead.
const OffEnv = "TAKT_NO_SELF_UPDATE"

// ErrOff is what every way to get or install another build answers when
// this machine's updates are off.
var ErrOff = errors.New("updates are off on this machine (" + OffEnv + " is set)")

// Off says whether updates are off here. A value that isn't a boolean
// counts as on: a typo must not let a pinned machine replace its program.
func Off() bool {
	v := os.Getenv(OffEnv)
	if v == "" {
		return false
	}
	off, err := strconv.ParseBool(v)
	return err != nil || off
}

// OffNote is why a machine on current doesn't move to want, and what a
// person does about it.
func OffNote(current, want string) (detail, fix string) {
	return fmt.Sprintf("version mismatch: this machine runs takt %s, the coordinator runs %s, and %s keeps it there", current, want, OffEnv),
		fmt.Sprintf("install takt %s on this machine by hand, then restart its worker", want)
}
