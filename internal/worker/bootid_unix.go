//go:build !windows && !darwin

package worker

import (
	"os"
	"strings"
)

// bootID changes each time the machine starts; "" when it can't be read.
func bootID() string {
	raw, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(raw))
}
