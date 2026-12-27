package model

import (
	"slices"
	"testing"
)

func TestParseSeatLock(t *testing.T) {
	for in, want := range map[string]string{
		"one=~/turn.lock":        "~/turn.lock",
		" One = /var/turn.lock/": "/var/turn.lock",
		`one=C:\locks\turn`:      `C:\locks\turn`,
		"one=":                   "",
	} {
		if seat, folder, err := ParseSeatLock(in); err != nil || seat != "one" || folder != want {
			t.Errorf("%q: %q %q %v", in, seat, folder, err)
		}
	}
	for _, in := range []string{"one", "=~/x", "one=x", "one=~", "one=~/", "one=/", "one=~/..", `one=C:\`, "one=~/a:b", "one=/a\nb", "a b=/x"} {
		if _, folder, err := ParseSeatLock(in); err == nil {
			t.Errorf("%q was taken as %q", in, folder)
		}
	}
	locks := WithSeatLock(WithSeatLock([]string{"two=/2"}, "one", "/1"), "two", "/3")
	if !slices.Equal(locks, []string{"one=/1", "two=/3"}) || (Machine{SeatLocks: locks}).SeatLock("two") != "/3" {
		t.Errorf("%v", locks)
	}
	if locks = WithSeatLock(locks, "one", ""); !slices.Equal(locks, []string{"two=/3"}) {
		t.Errorf("%v", locks)
	}
}
