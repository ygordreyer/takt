package worker

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"takt.now/takt/internal/model"
)

func TestWrapperWords(t *testing.T) {
	for _, tc := range []struct {
		in      string
		windows bool
		want    []string
	}{
		{`/opt/wrap`, false, []string{"/opt/wrap"}},
		{`  /opt/wrap  --scope "two words" 'a "b"' x\ y ""`, false, []string{"/opt/wrap", "--scope", "two words", `a "b"`, "x y", ""}},
		{`"C:\Program Files\wrap.exe" --log C:\logs\`, true, []string{`C:\Program Files\wrap.exe`, "--log", `C:\logs\`}},
		{`["/opt/my wrap", "--", "a\"b"]`, false, []string{"/opt/my wrap", "--", `a"b`}},
	} {
		got, err := wrapperWords(tc.in, tc.windows)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %q, %v", tc.in, got, err)
		}
	}
	for _, in := range []string{`"open`, `x\`, `[]`, `["a", 1]`, `""`} {
		if got, err := wrapperWords(in, false); err == nil {
			t.Errorf("%s: accepted as %q", in, got)
		}
	}
}

func TestAWrapperThatIsMissingIsAnError(t *testing.T) {
	t.Setenv(JobWrapperEnv, filepath.Join(t.TempDir(), "gone")+" --x")
	if argv, err := jobWrapper(); err == nil || argv != nil {
		t.Fatalf("got %q, %v", argv, err)
	}
	if item, ok := wrapperReadiness(); !ok || !item.Blocking {
		t.Fatalf("the machine's card says nothing of it: %+v", item)
	}
	res := RunExec(t.Context(), ExecRequest{JobID: "j", Command: "echo ran", WorkDir: t.TempDir()}, nil)
	if res.InfraError == "" || !strings.Contains(res.InfraError, JobWrapperEnv) {
		t.Fatalf("a job ran bare: %+v", res)
	}
}

// A container or VM job's processes can't start through the wrapper, so
// they don't start, and the machine doesn't offer to run them.
func TestAWrappedMachineRefusesContainersAndVMs(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(JobWrapperEnv, `["`+strings.ReplaceAll(exe, `\`, `\\`)+`"]`)
	snap := ExecRequest{JobID: "j", SnapshotRef: "refs/takt/x", RepoID: "r"}
	container, windowsVM := snap, snap
	container.Container = &model.Container{}
	windowsVM.Features = []string{"windows-vm"}
	for _, req := range []ExecRequest{container, windowsVM} {
		if res := RunExec(t.Context(), req, nil); !strings.Contains(res.InfraError, "container or VM job") {
			t.Errorf("%+v: %+v", req, res)
		}
	}
	got := wrappedFeatures([]string{runtime.GOOS, "arm64", "docker", "linux-vm", "kvm", "macos-vm", "windows-vm", "macos-native"})
	if want := []string{runtime.GOOS, "arm64", "macos-native"}; !slices.Equal(got, want) {
		t.Errorf("offers %v, want %v", got, want)
	}
}
