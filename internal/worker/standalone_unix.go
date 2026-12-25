//go:build !windows

package worker

// runWithoutWindow has nothing to do where a program opens no window.
func runWithoutWindow([]string) (code int, ran bool) { return 0, false }
