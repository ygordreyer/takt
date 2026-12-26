//go:build !linux

package worker

import (
	"fmt"
	"os"
	"testing"
)

// Interactive mode's slices are Linux's: macOS and Windows lower the jobs'
// own processes (lowjobs_darwin.go, lowjobs_windows.go).

func interactiveHostSafe() bool { return !testing.Testing() }

func containerCgroupParent() string { return "" }

func setContainersSlice(bool) string { return "" }

func containersSliceInstalled() bool { return false }

func containersNeedSetup() bool { return false }

// RunSetupInteractive is `takt machine setup-interactive`, which only Linux needs.
func RunSetupInteractive([]string) int {
	fmt.Fprintln(os.Stderr, "takt machine setup-interactive: only Linux needs it; here Interactive mode keeps its cores and memory free and lowers its jobs without it")
	return 0
}
