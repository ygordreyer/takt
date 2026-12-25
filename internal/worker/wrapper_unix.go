//go:build !windows

package worker

import (
	"fmt"
	"os"
)

func runJobShell([]string) int {
	fmt.Fprintln(os.Stderr, "takt worker job-shell runs on Windows only")
	return 2
}
