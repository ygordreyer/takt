package selfupdate

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// The worker of a whole-machine Linux install runs as Takt's account, which
// can't run the package manager. It asks root instead: it writes the version
// it wants to RequestFile in its state folder and exits, and its service
// runs takt system repair as root before it starts again, which takes the
// request (TakeRequest), has the package manager install that version
// (Apply), and writes what happened to ResultFile for the worker it starts.

const (
	RequestFile = "package-update-request"
	ResultFile  = "package-update.json"
)

// Result is what a package update did.
type Result struct {
	Want   string    `json:"want"`
	OK     bool      `json:"ok"`
	Detail string    `json:"detail,omitempty"`
	Fix    string    `json:"fix,omitempty"`
	At     time.Time `json:"at"`
}

// RetryAfter is how long a machine waits before it asks its package manager
// again for a version it didn't have.
const RetryAfter = time.Hour

// Fresh says whether r answers for want recently enough not to ask again.
func (r Result) Fresh(want string, now time.Time) bool {
	return r.Want == want && now.Sub(r.At) < RetryAfter
}

// WriteRequest asks root for want (the worker's side).
func WriteRequest(state, want string) error {
	if Off() {
		return ErrOff
	}
	if !IsRelease(want) {
		return fmt.Errorf("%q isn't a release's version", want)
	}
	return writeAtomic(filepath.Join(state, RequestFile), []byte(want+"\n"))
}

// TakeRequest reads and removes the worker's request (root's side). The
// folder is the worker's account's, so only a plain file is read, and only
// a release's version is taken from it.
func TakeRequest(state string) (string, bool) {
	path := filepath.Join(state, RequestFile)
	st, err := os.Lstat(path)
	if err != nil {
		return "", false
	}
	if !st.Mode().IsRegular() {
		_ = os.Remove(path)
		return "", false
	}
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	data, err := io.ReadAll(io.LimitReader(f, 100))
	f.Close()
	_ = os.Remove(path)
	want := strings.TrimSpace(string(data))
	if err != nil || !IsRelease(want) {
		return "", false
	}
	return want, true
}

// WriteResult records r for the worker.
func WriteResult(state string, r Result) error {
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(state, ResultFile), append(data, '\n'))
}

// ReadResult is the last package update's result, if any.
func ReadResult(state string) (Result, bool) {
	data, err := os.ReadFile(filepath.Join(state, ResultFile))
	if err != nil {
		return Result{}, false
	}
	var r Result
	if json.Unmarshal(data, &r) != nil {
		return Result{}, false
	}
	return r, true
}

// writeAtomic writes data to path through a new file renamed over it, so
// root never writes through a link someone put at path.
func writeAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp.Name(), 0o644)
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return errors.Join(fmt.Errorf("writing %s", path), err)
	}
	return nil
}
