//go:build !windows

package worker

func systemEnvNames() []string { return nil }

func sameEnvName(a, b string) bool { return a == b }

func envFold(name string) string { return name }
