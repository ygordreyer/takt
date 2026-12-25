package worker

import (
	"slices"
	"testing"
)

func TestAttemptScopes(t *testing.T) {
	got := attemptScopes("0::/user.slice/takt.slice/takt-20260102-a1-r0.scope/inner\n1:x:/other.scope\n")
	if !slices.Equal(got, []string{"20260102-a1-r0"}) {
		t.Errorf("%v", got)
	}
}
