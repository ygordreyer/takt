package coord

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"takt.now/takt/internal/joblog"
	"takt.now/takt/internal/model"
)

// followHeader is the response header a coordinator that follows a log
// sets, to the job's state when the follow started; one from before
// --follow sends the log once without it.
const followHeader = "X-Takt-Follow"

// followEvery is how often a followed log is read again for what was added.
var followEvery = 250 * time.Millisecond

// followLog serves job id's log from offset and what is added to it,
// until the job ends or the client goes away.
func (c *Coordinator) followLog(w http.ResponseWriter, r *http.Request, id string, offset int64) {
	j, ok, err := c.store.GetJob(id)
	if err != nil || !ok {
		http.Error(w, "not found", 404)
		return
	}
	w.Header().Set(followHeader, string(j.State))
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	_ = rc.Flush()
	var f *os.File
	defer func() {
		if f != nil {
			f.Close()
		}
	}()
	for {
		// Read the state before the log: a job that ended has all its
		// output in the file by then, so the read after it is the last.
		cur, ok, _ := c.store.GetJob(id)
		over := !ok || cur.State.Terminal()
		if ok {
			j = cur
		}
		if f == nil && j.LogPath != "" {
			if f, err = os.Open(j.LogPath); err == nil && offset > 0 {
				_, err = f.Seek(offset, io.SeekStart)
			}
			if err != nil && f != nil {
				f.Close()
				f = nil
			}
		}
		if f != nil {
			if _, err := io.Copy(w, f); err != nil {
				return
			}
			if rc.Flush() != nil {
				return
			}
		}
		if over {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(followEvery):
		}
	}
}

// FollowLogs copies job id's log to w as it grows, until the job ends,
// and returns the job's state when it started following (a job already
// over prints its whole log and returns at once). A dropped connection
// is resumed where it left off, unless the coordinator stays away for
// GoneAfter. Takt's own lines are marked in it (joblog.NewSplitter).
func (c *Client) FollowLogs(ctx context.Context, id string, w io.Writer) (model.JobState, error) {
	ctx, done := c.Attend(ctx, nil)
	defer done()
	state, err := c.followEnd(ctx, id, w)
	return state, goneOr(ctx, err)
}

func (c *Client) followEnd(ctx context.Context, id string, w io.Writer) (model.JobState, error) {
	var offset int64
	var first model.JobState
	backoff := 200 * time.Millisecond
	for {
		cw := &countWriter{w: w}
		state, err := c.followOnce(ctx, id, offset, cw)
		offset += cw.n
		if first == "" {
			first = state
		}
		if err == nil || ctx.Err() != nil || !isTransientCoordError(err) {
			if ctx.Err() != nil && err != nil {
				err = ctx.Err()
			}
			return first, err
		}
		select {
		case <-ctx.Done():
			return first, ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, time.Second)
	}
}

func (c *Client) followOnce(ctx context.Context, id string, offset int64, w io.Writer) (model.JobState, error) {
	req, err := c.newRequest(ctx, "GET", "/jobs/"+url.PathEscape(id)+"/logs?follow=1&offset="+strconv.FormatInt(offset, 10), nil)
	if err != nil {
		return "", err
	}
	resp, err := c.do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		msg, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("%s", strings.TrimSpace(string(msg)))
	}
	state := resp.Header.Get(followHeader)
	if state == "" {
		return "", errors.New("the coordinator runs an older Takt that can't follow a log; update it, or use takt wait")
	}
	_, err = io.Copy(w, resp.Body)
	return model.JobState(state), err
}

type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// UntilResult is how a wait for a log line ended.
type UntilResult struct {
	Line    string         // the line that matched
	Matched bool           // a line matched; else the job ended first
	WasOver model.JobState // the job's state when the wait started
}

// LogsUntil follows job id's log until a line matches re, and returns
// that line; when the job ends first, Matched is false. Each line read
// goes on too, the job's to w and Takt's to notes (nil discards them).
func (c *Client) LogsUntil(ctx context.Context, id string, re *regexp.Regexp, w, notes io.Writer) (UntilResult, error) {
	if w == nil {
		w = io.Discard
	}
	if notes == nil {
		notes = io.Discard
	}
	fctx, cancel := context.WithCancel(ctx)
	defer cancel()
	job := &lineMatcher{re: re, w: w, onMatch: cancel}
	takt := &lineMatcher{re: re, w: notes, onMatch: cancel}
	out := joblog.NewSplitter(job, takt)
	state, err := c.FollowLogs(fctx, id, out)
	for _, m := range []*lineMatcher{job, takt} {
		if m.matched {
			return UntilResult{Line: m.line, Matched: true, WasOver: state}, nil
		}
	}
	if err != nil {
		return UntilResult{WasOver: state}, err
	}
	_ = out.Flush()
	for _, m := range []*lineMatcher{job, takt} {
		if m.finish() { // a last line without a newline
			return UntilResult{Line: m.line, Matched: true, WasOver: state}, nil
		}
	}
	return UntilResult{WasOver: state}, nil
}

// lineMatcher passes what it is given to w a line at a time and stops
// at the first line re matches.
type lineMatcher struct {
	re      *regexp.Regexp
	w       io.Writer
	onMatch func()
	buf     []byte
	matched bool
	line    string
}

func (m *lineMatcher) Write(p []byte) (int, error) {
	if m.matched {
		return len(p), nil
	}
	m.buf = append(m.buf, p...)
	for {
		i := bytes.IndexByte(m.buf, '\n')
		if i < 0 {
			return len(p), nil
		}
		line := m.buf[:i+1]
		_, _ = m.w.Write(line)
		m.buf = m.buf[i+1:]
		if m.re.Match(bytes.TrimRight(line, "\r\n")) {
			m.matched, m.line = true, strings.TrimRight(string(line), "\r\n")
			m.onMatch()
			return len(p), nil
		}
	}
}

// finish checks the last line, one the log ended without a newline on.
func (m *lineMatcher) finish() bool {
	if m.matched || len(m.buf) == 0 {
		return m.matched
	}
	_, _ = m.w.Write(m.buf)
	if m.re.Match(m.buf) {
		m.matched, m.line = true, string(m.buf)
	}
	m.buf = nil
	return m.matched
}
