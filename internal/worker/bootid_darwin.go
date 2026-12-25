package worker

import "golang.org/x/sys/unix"

// bootID changes each time the machine starts; "" when it can't be read.
func bootID() string {
	id, _ := unix.Sysctl("kern.bootsessionuuid")
	return id
}
