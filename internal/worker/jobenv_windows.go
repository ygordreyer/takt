package worker

import (
	"slices"
	"strings"

	"golang.org/x/sys/windows/registry"
)

// systemEnvNames adds the variables set for the whole machine: every
// process on it has those, a project's guest setup puts its own there
// (winSetupScript), and whoever started the worker didn't.
func systemEnvNames() []string {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\Session Manager\Environment`, registry.QUERY_VALUE)
	if err != nil {
		return basicWindowsEnv
	}
	defer k.Close()
	names, _ := k.ReadValueNames(-1)
	return slices.Concat(basicWindowsEnv, names)
}

func sameEnvName(a, b string) bool { return strings.EqualFold(a, b) }

func envFold(name string) string { return strings.ToUpper(name) }
