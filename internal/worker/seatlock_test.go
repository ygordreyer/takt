package worker

import (
	"encoding/json"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func seatLockJob(t *testing.T, job string) (dir, folder string, req *ExecRequest) {
	t.Helper()
	dir = launchDir(t, job)
	folder = filepath.Join(t.TempDir(), "turn.lock")
	return dir, folder, &ExecRequest{JobID: job, Command: "build --token=hidden", SubmittedFrom: "desk",
		SeatLocks: []SeatLock{{Seat: "one", Folder: folder}}}
}

func TestSeatLockTakenAndLetGo(t *testing.T) {
	dir, folder, req := seatLockJob(t, "a")
	if out, err := takeSeatLocks(dir, req); out != nil || err != nil {
		t.Fatal(out, err)
	}
	holder := readHolder(folder)
	if !heldBy(holder, "a-r0") || heldBy(holder, "a-r") || heldBy(holder, "") || strings.Contains(holder, "hidden") || !strings.Contains(holder, "\npurpose: build\n") {
		t.Errorf("holder: %s", holder)
	}
	if !slices.Contains(req.Env, seatLocksEnv+"="+folder) {
		t.Errorf("env: %v", req.Env)
	}
	if now := seatLocksNow(SeatLockArgs([]string{"one=" + folder})); now["one"].Held != "another Takt job" {
		t.Errorf("a probe says %+v", now)
	}
	// Another attempt can't have it, and doesn't take it away.
	other := filepath.Join(t.TempDir(), "other")
	if err := os.Mkdir(other, 0o700); err != nil {
		t.Fatal(err)
	}
	second := &ExecRequest{JobID: "b", Command: "x", SeatLocks: req.SeatLocks}
	if out, err := takeSeatLocks(other, second); err != nil || out == nil || out.Held != "another Takt job" || len(second.Env) > 0 {
		t.Errorf("a second one: %+v, %v", out, err)
	}
	if err := letGoSeatLocks(other, "b-r0"); err != nil || !heldBy(readHolder(folder), "a-r0") {
		t.Errorf("after the second one: %v, %s", err, readHolder(folder))
	}
	// One under its seat is told of the lock, and leaves it alone.
	inner := &ExecRequest{JobID: "c", SeatLocks: []SeatLock{{Seat: "one", Folder: folder, Under: "a-r0"}}}
	if out, err := takeSeatLocks(other, inner); out != nil || err != nil || !slices.Contains(inner.Env, seatLocksEnv+"="+folder) {
		t.Errorf("one under it: %+v, %v, %v", out, err, inner.Env)
	}
	if res, err := AttemptGone("a", 0); err != nil || !res.Gone {
		t.Fatalf("%+v, %v", res, err)
	}
	if _, err := os.Lstat(folder); err == nil {
		t.Error("the lock is still there")
	}
	if now := seatLocksNow(SeatLockArgs([]string{"one=" + folder})); len(now) > 0 {
		t.Errorf("a probe says %+v", now)
	}
}

// Of several locks a job gets all or none.
func TestSeatLocksAllOrNone(t *testing.T) {
	dir, folder, req := seatLockJob(t, "a")
	second := filepath.Join(filepath.Dir(folder), "second.lock")
	if err := os.Mkdir(second, 0o755); err != nil {
		t.Fatal(err)
	}
	req.SeatLocks = append(req.SeatLocks, SeatLock{Seat: "two", Folder: second})
	out, err := takeSeatLocks(dir, req)
	if err != nil || out == nil || out.Seat != "two" || out.Held != "nobody is named in it" {
		t.Fatalf("%+v, %v", out, err)
	}
	if _, err := os.Lstat(folder); err == nil {
		t.Error("the first lock is still held")
	}
	if _, err := os.Lstat(second); err != nil {
		t.Error("somebody else's lock is gone")
	}
}

func TestSeatLockThatCannotBeMade(t *testing.T) {
	dir, _, req := seatLockJob(t, "a")
	for _, folder := range []string{"/no/such/folder.lock", "no-whole-path"} {
		req.SeatLocks[0].Folder = folder
		if out, err := takeSeatLocks(dir, req); err != nil || out == nil || out.Trouble == "" || out.Held != "" || out.Unseen {
			t.Errorf("%s: %+v, %v", folder, out, err)
		}
		if now := seatLocksNow(SeatLockArgs([]string{"one=" + folder})); now["one"].Trouble == "" {
			t.Errorf("%s: a probe says %+v", folder, now)
		}
	}
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		return
	}
	closed := t.TempDir()
	if err := os.Chmod(closed, 0o500); err != nil {
		t.Fatal(err)
	}
	req.SeatLocks[0].Folder = closed + "/turn.lock"
	if out, err := takeSeatLocks(dir, req); err != nil || out == nil || out.Trouble == "" || !out.Unseen {
		t.Errorf("in a folder it can't write to: %+v, %v", out, err)
	}
}

// The runner died after it made the folder, before it named itself in it,
// or while it took it away.
func TestSeatLockAfterACrashHalfway(t *testing.T) {
	dir, folder, _ := seatLockJob(t, "a")
	if err := noteLocks(dir, []string{folder}); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	if res, err := AttemptGone("a", 0); err != nil || res.Gone || !strings.Contains(res.Left, folder) {
		t.Errorf("it can't tell whose the lock is: %+v, %v", res, err)
	}
	if err := os.Remove(folder); err != nil {
		t.Fatal(err)
	}
	aside := folder + ".a-r0"
	if err := os.Mkdir(aside, 0o755); err != nil {
		t.Fatal(err)
	}
	if res, err := AttemptGone("a", 0); err != nil || !res.Gone {
		t.Errorf("%+v, %v", res, err)
	}
	if _, err := os.Lstat(aside); err == nil {
		t.Error("a lock taken halfway away stays")
	}
}

// An attempt that finds the lock taken runs nothing, now or later.
func TestSeatLockedOutAttemptIsVoid(t *testing.T) {
	dir, folder, req := seatLockJob(t, "a")
	if err := os.Mkdir(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	ran := filepath.Join(filepath.Dir(folder), "ran")
	req.HoldsSeat, req.Command = true, "echo > "+ran
	raw, _ := json.Marshal(req)
	if err := os.WriteFile(filepath.Join(dir, "req.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	RunDetached(dir)
	var res ExecResult
	raw, _ = os.ReadFile(filepath.Join(dir, "result.json"))
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	if res.SeatLocked == nil || !IsLaunchVoid(res.InfraError) {
		t.Errorf("%s", raw)
	}
	if _, voided := launchState(dir); !voided {
		t.Error("the attempt could still start")
	}
	if _, err := os.Lstat(ran); err == nil {
		t.Error("the command ran")
	}
}

func TestHolderWords(t *testing.T) {
	for in, want := range map[string]string{
		"":                            "nobody is named in it",
		"\n \n":                       "nobody is named in it",
		"who: me\npurpose: a; b\n":    "who: me, purpose: a, b",
		"\x1b[31mred\x07\r\nsecond":   "[31mred, second",
		strings.Repeat("long ", 1000): strings.Repeat("long ", 40) + "...",
	} {
		if got := holderWords(in); got != want {
			t.Errorf("%.40q: %q", in, got)
		}
	}
	if runtime.GOOS == "windows" {
		return
	}
	folder := t.TempDir()
	if err := os.Symlink("/dev/zero", filepath.Join(folder, holderFile)); err != nil {
		t.Fatal(err)
	}
	if got := readHolder(folder); got != "" {
		t.Errorf("a link was read: %d bytes", len(got))
	}
}

// ~ is the account's home folder, or refused: never another one the worker
// was started with.
func TestSeatLockInTheHomeFolder(t *testing.T) {
	u, err := user.Current()
	if err != nil {
		t.Skip(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(u.HomeDir, link); err != nil {
		link = u.HomeDir
	}
	for _, home := range []string{u.HomeDir, u.HomeDir + "/", link} {
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		if folder, err := lockFolder("~/turn.lock"); err != nil || folder != filepath.Join(u.HomeDir, "turn.lock") {
			t.Errorf("HOME=%s: %q, %v", home, folder, err)
		}
	}
	other := t.TempDir()
	t.Setenv("HOME", other)
	t.Setenv("USERPROFILE", other)
	const why = "the worker's home folder is not the account's: give the whole path"
	if now := seatLocksNow(SeatLockArgs([]string{"one=~/turn.lock"})); now["one"].Trouble != why {
		t.Errorf("another HOME: a probe says %+v", now)
	}
	req := &ExecRequest{JobID: "a", SeatLocks: []SeatLock{{Seat: "one", Folder: "~/turn.lock"}}}
	if out, err := takeSeatLocks(t.TempDir(), req); err != nil || out == nil || out.Trouble != why {
		t.Errorf("another HOME: %+v, %v", out, err)
	}
	if left, _ := os.ReadDir(other); len(left) > 0 {
		t.Errorf("it made %v", left)
	}
}
