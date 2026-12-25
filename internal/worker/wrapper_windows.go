package worker

import (
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

// wrapCmdLine puts the wrapper before cmd.exe's command line. cmd.exe
// reads its line raw, by rules no wrapper that takes arguments apart and
// quotes them again can keep, so the wrapper gets this program and the line
// in base64 instead, and `takt worker job-shell` runs cmd.exe with the line
// as it was.
func wrapCmdLine(wrapper []string, line string) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	words := append(append([]string(nil), wrapper...), exe, "worker", "job-shell", base64.RawURLEncoding.EncodeToString([]byte(line)))
	for i, w := range words {
		words[i] = syscall.EscapeArg(w)
	}
	return strings.Join(words, " "), nil
}

// runJobShell runs the cmd.exe command line in args[0] and returns its exit
// code: a wrapped job's shell.
func runJobShell(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: takt worker job-shell <command line, base64>")
		return 2
	}
	line, err := base64.RawURLEncoding.DecodeString(args[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, "takt worker job-shell:", err)
		return 2
	}
	cmd := exec.Command("cmd.exe")
	// No window: this program may be the windowless build, with no console
	// for cmd.exe to share.
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: string(line), CreationFlags: windows.CREATE_NO_WINDOW}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	err = cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "takt worker job-shell:", err)
		return 127
	}
	return 0
}
