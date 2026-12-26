package worker

import (
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// The Job Object of a running job gets the lowest weight and loses it again.
func TestARunningJobGoesLowAndBack(t *testing.T) {
	dir := launchDir(t, "lowjob")
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	name, err := windows.UTF16PtrFromString(jobObjectName("lowjob", 0))
	if err != nil {
		t.Fatal(err)
	}
	job, err := windows.CreateJobObject(nil, name)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(job)
	for _, on := range []bool{true, false, true, false} {
		said := strings.Join(applyInteractiveOS(on), "\n")
		if !strings.Contains(said, "1 running job is") {
			t.Errorf("%v: %s", on, said)
		}
		if low, err := weighedLow(job); err != nil || low != on {
			t.Errorf("%v: low %v, %v", on, low, err)
		}
	}
}
