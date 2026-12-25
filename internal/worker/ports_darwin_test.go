package worker

import (
	"strconv"
	"testing"
)

func TestParseLsofListeners(t *testing.T) {
	got := parseLsofListeners("p10\nf3\ntIPv4\nn127.0.0.1:3000\nf4\ntIPv6\nn*:3000\np11\nf9\ntIPv4\nn*:80\nf10\ntIPv6\nn[::1]:81\nf11\ntIPv6\nn[fe80:1::1]:82\n")
	want := []string{"127.0.0.1:3000 10", "[::]:3000 10", "0.0.0.0:80 11", "[::1]:81 11", "[fe80:1::1]:82 11"}
	if len(got) != len(want) {
		t.Fatalf("%v", got)
	}
	for i, l := range got {
		if s := l.addr.String() + " " + strconv.Itoa(l.pid); s != want[i] {
			t.Errorf("%s, want %s", s, want[i])
		}
	}
}
