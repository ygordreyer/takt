package worker

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/paths"
	"takt.now/takt/internal/program"
)

// A seat's lock folder (takt machine set M --seat-lock) is taken by making
// it, which only one can do. The attempt's runner makes it before anything
// of the job starts, and writes in its file "holder" whose it is. AttemptGone
// takes it away, with the proof that frees the seat, and only when holder
// names that attempt. Somebody else's lock is never touched.

// SeatLock is a lock folder an attempt needs.
type SeatLock struct {
	Seat   string `json:"seat"`
	Folder string `json:"folder"`
	// Under is the attempt around this one whose seat it borrows, and which
	// has the lock then.
	Under string `json:"under,omitempty"`
}

// SeatLockedOut says which lock an attempt couldn't get.
type SeatLockedOut struct {
	Seat string `json:"seat"`
	model.SeatLockState
	// Unseen: a probe, which only looks, doesn't notice the trouble.
	Unseen bool `json:"unseen,omitempty"`
}

const (
	holderFile = "holder"
	// seatLockFile lists in the attempt's runtime directory the folders it
	// made or was about to make.
	seatLockFile = "seat-locks"
	// seatLocksEnv tells the job's programs which lock folders are held for
	// them, so one that takes turns by itself doesn't wait for its own job.
	seatLocksEnv = "TAKT_SEAT_LOCKS"
)

// lockFolder is folder on this machine.
func lockFolder(folder string) (string, error) {
	if rest, ok := strings.CutPrefix(strings.ReplaceAll(folder, `\`, "/"), "~/"); ok {
		if _, system := paths.SystemInstall(); system {
			return "", errors.New("a system install has no home folder of its own: give the whole path")
		}
		home, err := accountHome()
		if err != nil {
			return "", err
		}
		folder = filepath.Join(home, rest)
	}
	if !filepath.IsAbs(folder) {
		return "", fmt.Errorf("%s is no whole path on this machine", folder)
	}
	return filepath.Clean(folder), nil
}

// accountHome is the home folder in the record of the account this worker
// runs as, where the other programs of that account look for ~. One started
// with another HOME gets an error: its ~ would be a lock of its own.
func accountHome() (string, error) {
	u, err := user.Current()
	if !windowsHost {
		// Current falls back on $HOME when it finds no record.
		u, err = user.LookupId(strconv.Itoa(os.Getuid()))
	}
	if err != nil {
		return "", fmt.Errorf("can't tell the account's home folder (%w): give the whole path", err)
	}
	own, err := os.UserHomeDir()
	if err != nil || filepath.Clean(own) != filepath.Clean(u.HomeDir) && !sameFolder(own, u.HomeDir) {
		return "", errors.New("the worker's home folder is not the account's: give the whole path")
	}
	return u.HomeDir, nil
}

func sameFolder(a, b string) bool {
	x, err := os.Stat(a)
	y, err2 := os.Stat(b)
	return err == nil && err2 == nil && os.SameFile(x, y)
}

// readHolder reads the holder file of a lock folder, "" when there is none.
func readHolder(folder string) string {
	name := filepath.Join(folder, holderFile)
	if st, err := os.Lstat(name); err != nil || !st.Mode().IsRegular() {
		return "" // opening a pipe would wait for its writer
	}
	f, err := os.Open(name)
	if err != nil {
		return ""
	}
	defer f.Close()
	raw, _ := io.ReadAll(io.LimitReader(f, 2048))
	return string(raw)
}

const holderWho = "who: Takt job pool"

func holderLine(key string) string { return "job: " + key }

// heldBy says whether holder names the attempt called key.
func heldBy(holder, key string) bool {
	return key != "" && slices.Contains(strings.Split(holder, "\n"), holderLine(key))
}

// lockHolder is who has a lock, for people. Another job isn't named: not
// everyone who sees this may know of it.
func lockHolder(folder string) string {
	holder := readHolder(folder)
	if slices.Contains(strings.Split(holder, "\n"), holderWho) {
		return "another Takt job"
	}
	return holderWords(holder)
}

// holderWords is a holder file in one short line.
func holderWords(holder string) string {
	var parts []string
	for line := range strings.SplitSeq(holder, "\n") {
		line = strings.Map(func(r rune) rune {
			switch {
			case r == ';':
				return ','
			case !unicode.IsPrint(r):
				return ' '
			}
			return r
		}, line)
		if line = strings.TrimSpace(line); line != "" {
			parts = append(parts, line)
		}
	}
	words := []rune(strings.Join(parts, ", "))
	if len(words) == 0 {
		return "nobody is named in it"
	}
	if len(words) > 200 {
		return string(words[:200]) + "..."
	}
	return string(words)
}

// seatLockArg opens the probe arguments that ask about a lock.
const seatLockArg = "seat-lock:"

// SeatLockArgs are the probe arguments that ask about a machine's locks.
func SeatLockArgs(locks []string) []string {
	var args []string
	for _, l := range locks {
		args = append(args, seatLockArg+l)
	}
	return args
}

// seatLocksNow says which of the locks a probe asks about can't be taken.
func seatLocksNow(args []string) map[string]model.SeatLockState {
	var out map[string]model.SeatLockState
	for _, a := range args {
		l, ok := strings.CutPrefix(a, seatLockArg)
		if !ok {
			continue
		}
		seat, folder, _ := strings.Cut(l, "=")
		folder, err := lockFolder(folder)
		if err == nil {
			if _, err = os.Lstat(folder); errors.Is(err, os.ErrNotExist) {
				if _, err = os.Stat(filepath.Dir(folder)); err == nil {
					continue // free
				}
			}
		}
		if out == nil {
			out = map[string]model.SeatLockState{}
		}
		if err != nil {
			out[seat] = model.SeatLockState{Trouble: err.Error()}
		} else {
			out[seat] = model.SeatLockState{Held: lockHolder(folder)}
		}
	}
	return out
}

// takeSeatLocks makes the lock folders req needs and lists in its
// environment those that are held for it. It says which one it couldn't get,
// and has none of them then.
func takeSeatLocks(dir string, req *ExecRequest) (*SeatLockedOut, error) {
	key := AttemptKey(req.JobID, req.Attempt)
	var held []string
	for _, l := range req.SeatLocks {
		folder, err := lockFolder(l.Folder)
		out := &SeatLockedOut{Seat: l.Seat}
		switch {
		case err != nil && l.Under != "":
			continue // the job around it got its seat without this lock
		case err != nil:
			out.Trouble = err.Error()
		case l.Under != "":
			if heldBy(readHolder(folder), l.Under) {
				held = append(held, folder)
			}
			continue
		case slices.Contains(held, folder):
			continue // two seats, one folder
		default:
			if out.SeatLockState, err = makeSeatLock(dir, folder, key, req); err != nil {
				return nil, errors.Join(err, letGoSeatLocks(dir, key))
			}
		}
		if out.SeatLockState != (model.SeatLockState{}) {
			seen := seatLocksNow(SeatLockArgs([]string{l.Seat + "=" + l.Folder}))[l.Seat]
			out.Unseen = out.Trouble != "" && seen.Trouble == ""
			return out, letGoSeatLocks(dir, key)
		}
		held = append(held, folder)
	}
	if len(held) > 0 {
		req.Env = append(req.Env, seatLocksEnv+"="+strings.Join(held, string(os.PathListSeparator)))
	}
	return nil, nil
}

// makeSeatLock makes one lock folder, noted in dir first: a crash at any
// moment leaves a lock that can be told from somebody else's, but for one
// between making it and naming its holder.
func makeSeatLock(dir, folder, key string, req *ExecRequest) (model.SeatLockState, error) {
	var free model.SeatLockState
	before, err := notedLocks(dir)
	if err == nil {
		err = noteLocks(dir, append(slices.Clone(before), folder))
	}
	if err != nil {
		return free, fmt.Errorf("record the seat lock: %w", err)
	}
	if err := os.Mkdir(folder, 0o755); err != nil {
		state := model.SeatLockState{Trouble: err.Error()}
		if errors.Is(err, os.ErrExist) {
			state = model.SeatLockState{Held: lockHolder(folder)}
		}
		return state, noteLocks(dir, before) // this one isn't ours
	}
	purpose := program.First(req.Command, windowsHost)
	if purpose == "" {
		purpose = "a command"
	}
	from := req.SubmittedFrom
	if from == "" {
		from = "this fleet"
	}
	holder := fmt.Sprintf("%s\n%s\nfrom: %s\npurpose: %s\nstarted: %s\n", holderWho, holderLine(key),
		holderWords(from), holderWords(purpose), time.Now().Format(time.RFC3339))
	if err := createOnce(folder, holderFile, holder); err != nil {
		// Made just now, by this process: the one time it goes without a
		// holder that says so.
		return free, errors.Join(fmt.Errorf("write the seat lock's holder: %w", err),
			ignoreGone(os.Remove(filepath.Join(folder, holderFile))), os.Remove(folder))
	}
	return free, nil
}

func ignoreGone(err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func notedLocks(dir string) (folders []string, err error) {
	raw, err := os.ReadFile(filepath.Join(dir, seatLockFile))
	if err != nil {
		return nil, ignoreGone(err)
	}
	err = json.Unmarshal(raw, &folders)
	return folders, err
}

func noteLocks(dir string, folders []string) error {
	raw, err := json.Marshal(folders)
	if err != nil {
		return err
	}
	tmp := seatLockFile + ".tmp"
	if err := ignoreGone(os.Remove(filepath.Join(dir, tmp))); err != nil {
		return err
	}
	if err := createOnce(dir, tmp, string(raw)); err != nil {
		return err
	}
	if err := os.Rename(filepath.Join(dir, tmp), filepath.Join(dir, seatLockFile)); err != nil {
		return err
	}
	syncDir(dir)
	return nil
}

// letGoSeatLocks takes away the locks of the attempt called key, whose
// runtime directory is dir. An error names one that may be its own and
// stays.
func letGoSeatLocks(dir, key string) error {
	folders, err := notedLocks(dir)
	if err != nil {
		return fmt.Errorf("the record of its seat locks: %w", err)
	}
	var errs []error
	for _, folder := range folders {
		// Renamed first, so the lock goes in one step, holder and all.
		aside := folder + "." + key
		holder := readHolder(folder)
		_, err := os.Lstat(folder)
		switch {
		case heldBy(holder, key):
			err = os.Rename(folder, aside)
		case errors.Is(err, os.ErrNotExist):
			err = nil
		case err == nil && holder == "":
			err = errors.New("nothing in it says whose it is, so it stays; remove it by hand once nobody uses it")
		}
		if err == nil {
			err = os.RemoveAll(aside)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("its seat lock %s: %w", folder, err))
		}
	}
	return errors.Join(errs...)
}

// lockedOut ends an attempt that didn't get its lock. It uses up the
// attempt first, so nothing of it can start any more.
func (req *ExecRequest) lockedOut(l SeatLockedOut, out io.Writer) ExecResult {
	if err := createOnce(req.gate.dir, launchFile, launchVoided); err != nil && !errors.Is(err, os.ErrExist) {
		return ExecResult{ExitCode: 1, InfraError: err.Error()}
	}
	fmt.Fprintf(out, "takt: the lock of its %s seat can't be taken here now (%s), so the command wasn't started\n", l.Seat, l.Held+l.Trouble)
	return ExecResult{ExitCode: 1, InfraError: LaunchVoid + ": its seat lock is taken", SeatLocked: &l}
}
