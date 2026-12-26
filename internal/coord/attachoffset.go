package coord

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"takt.now/takt/internal/joblog"
)

// countingWriter counts what comes from a job's worker as it reaches the
// log, and records how far it got (base+n) next to the log: a coordinator
// that restarts attaches again from there. The log's size can't serve, since
// it also holds the coordinator's notes ("the link to … dropped"), which the
// worker never sent.
//
// Each write is announced in the record first, with the log's size, and
// confirmed after it, so a coordinator that crashes in between can tell
// whether it was made.
type countingWriter struct {
	w      io.Writer
	n      int64
	base   int64
	log    string // the log's path; its record is next to it
	held   []byte // the start of what may be a mark, which no note may split
	record *os.File
}

func (c *countingWriter) Write(p []byte) (int, error) {
	data := append(c.held, p...)
	whole := len(data) - joblog.PartialMark(data)
	c.held = bytes.Clone(data[whole:])
	if err := c.write(data[:whole]); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *countingWriter) write(p []byte) error {
	if len(p) == 0 {
		return nil
	}
	if st, err := os.Stat(c.log); err == nil {
		c.put(fmt.Sprintf("%d %d", st.Size(), len(p)))
	}
	n, err := c.w.Write(p)
	c.n += int64(n)
	c.put("")
	return err
}

// put records how far the log is, and the write that is about to be made.
// It overwrites the record in place, at one length: a crash never leaves it
// empty or half written.
func (c *countingWriter) put(pending string) {
	if c.record == nil {
		f, err := os.OpenFile(attachOffsetPath(c.log), os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return
		}
		c.record = f
	}
	_, _ = c.record.WriteAt(fmt.Appendf(nil, "%-20d %-40s\n", c.base+c.n, pending), 0)
}

// end is called when no more comes. When the link dropped, what was held
// back comes again with the next attach.
func (c *countingWriter) end(dropped bool) {
	if !dropped {
		_ = c.write(c.held)
	}
	c.held = nil
	if c.record != nil {
		_ = c.record.Close()
		c.record = nil
	}
}

func attachOffsetPath(logPath string) string { return logPath + ".offset" }

// readAttachOffset is how much of what the job's worker sent its log already
// has. Without a record nothing has come yet. One that an earlier Takt left
// empty as it crashed leaves only the log's size to go by.
func readAttachOffset(logPath string) int64 {
	data, err := os.ReadFile(attachOffsetPath(logPath))
	if err != nil {
		return 0
	}
	var size int64
	if st, err := os.Stat(logPath); err == nil {
		size = st.Size()
	}
	var nums []int64
	for _, field := range strings.Fields(string(data)) {
		n, err := strconv.ParseInt(field, 10, 64)
		if err != nil {
			return size
		}
		nums = append(nums, n)
	}
	switch len(nums) {
	case 1:
		return nums[0]
	case 3: // it crashed around a write: what the log grew by, up to the write's length
		return nums[0] + min(max(size-nums[1], 0), nums[2])
	}
	return size
}
