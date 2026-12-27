package model

import (
	"fmt"
	"path"
	"slices"
	"strings"
)

// A seat may have a lock folder on a machine (takt machine set M
// --seat-lock): whoever makes the folder has the turn there, jobs and
// programs outside Takt alike.

// ParseSeatLock reads seat=folder; no folder takes the seat's lock away.
// The folder is absolute, or in the home folder (~/) of the account the
// machine's worker runs as, which alone can tell where that is.
func ParseSeatLock(s string) (seat, folder string, err error) {
	seat, folder, ok := strings.Cut(s, "=")
	seat, folder = strings.ToLower(strings.TrimSpace(seat)), strings.TrimSpace(folder)
	if !ok || !labelRe.MatchString(seat) {
		return "", "", fmt.Errorf("seat lock %q: give a seat and its lock folder, such as 'unity=~/unity.lock'", s)
	}
	if folder == "" {
		return seat, "", nil
	}
	slashed := strings.ReplaceAll(folder, `\`, "/")
	drive := len(slashed) > 3 && slashed[1] == ':' && slashed[2] == '/'
	inPlace := slashed
	if drive {
		inPlace = slashed[2:]
	}
	if !drive && !strings.HasPrefix(slashed, "/") && !strings.HasPrefix(slashed, "~/") {
		return "", "", fmt.Errorf("seat lock %q: the folder must start with / or ~/", s)
	}
	if base := path.Base(inPlace); base == "/" || base == "~" || base == "." || base == ".." || strings.ContainsAny(inPlace, ":;\n\r\x00") {
		return "", "", fmt.Errorf("seat lock %q: that can't be a lock folder", s)
	}
	return seat, strings.TrimRight(folder, `/\`), nil
}

// SeatLock is seat's lock folder on m, or "".
func (m Machine) SeatLock(seat string) string {
	for _, l := range m.SeatLocks {
		if folder, ok := strings.CutPrefix(l, seat+"="); ok {
			return folder
		}
	}
	return ""
}

// WithSeatLock is locks with seat's folder changed, or without it for "".
func WithSeatLock(locks []string, seat, folder string) []string {
	out := slices.DeleteFunc(slices.Clone(locks), func(l string) bool { return strings.HasPrefix(l, seat+"=") })
	if folder != "" {
		out = append(out, seat+"="+folder)
	}
	slices.Sort(out)
	return out
}

// SeatLockState is why a seat's lock can't be taken on a machine now.
type SeatLockState struct {
	Held    string `json:"held,omitempty"`    // who has it, by its own word
	Trouble string `json:"trouble,omitempty"` // the folder can't be made there at all
}
