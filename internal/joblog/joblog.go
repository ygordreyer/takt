// Package joblog keeps what Takt says in a job's log apart from what the
// job wrote.
//
// A job's output and Takt's own lines (an image it pulls, a link that
// dropped, a prepare step) are one stream, in the order they happened: in
// the runner's file, over the link, in the coordinator's log. Takt's part
// of it stands between two marks. A reader takes the marks out again: takt
// run writes the job's part to stdout and Takt's to stderr, and a person or
// an agent who reads the whole log sees both.
//
// The marks are terminal strings no terminal shows (ECMA-48 APC). Each note
// is one write with its marks, so it may land in the middle of a line of
// the job's, and the job's bytes are whole once it is taken out.
package joblog

import (
	"bytes"
	"io"
	"strings"
)

const (
	opens  = "\x1b_takt(\x1b\\" // a note starts
	closes = "\x1b_takt)\x1b\\" // and ends

	// PrepareStart and PrepareEnd stand around what a project's prepare
	// step prints: the shell that runs it writes them, and notes may come
	// between. PrepareEnd also ends what a run that was killed left open,
	// so each attempt's part of a log starts with it.
	PrepareStart = "\x1b_takt[\x1b\\"
	PrepareEnd   = "\x1b_takt]\x1b\\"

	lead    = "\x1b_takt" // what every mark starts with
	markLen = len(opens)
)

type noteWriter struct{ own, notes io.Writer }

func (n *noteWriter) Write(p []byte) (int, error) { return n.notes.Write(p) }

type marker struct{ w io.Writer }

func (m marker) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	text := Strip(p)
	b := make([]byte, 0, len(text)+2*markLen)
	b = append(append(append(b, opens...), text...), closes...)
	if _, err := m.w.Write(b); err != nil {
		return 0, err
	}
	return len(p), nil
}

// Notes returns a writer for what Takt itself says in the log w. Whatever
// is handed it is Takt's; the job's own output goes to Own of it.
func Notes(w io.Writer) io.Writer {
	switch w := w.(type) {
	case nil:
		return nil
	case *noteWriter:
		return w
	}
	return &noteWriter{own: w, notes: marker{w}}
}

// Apart is Notes for a job whose output goes straight to a person: notes
// has what Takt says, without marks.
func Apart(own, notes io.Writer) io.Writer { return &noteWriter{own: own, notes: notes} }

// Own is where the job's output goes when notes go to w.
func Own(w io.Writer) io.Writer {
	if n, ok := w.(*noteWriter); ok {
		return n.own
	}
	return w
}

// WithOwn is w with its job's output, and marked notes, going to own.
func WithOwn(w, own io.Writer) io.Writer {
	if n, ok := w.(*noteWriter); ok {
		if _, marked := n.notes.(marker); !marked {
			return &noteWriter{own: own, notes: n.notes}
		}
	}
	return Notes(own)
}

// Strip returns b without its marks.
func Strip(b []byte) []byte {
	if !bytes.Contains(b, []byte(lead)) {
		return b
	}
	for _, m := range []string{opens, closes, PrepareStart, PrepareEnd} {
		b = bytes.ReplaceAll(b, []byte(m), nil)
	}
	return b
}

// Splitter takes a marked log apart again, however it is cut into writes.
type Splitter struct {
	own, notes io.Writer
	held       []byte // the start of what may be a mark
	note       int    // how many notes it is in: one may land inside another
	prepare    bool
	last       byte // the last byte written to either
	noted      byte // the last byte written to notes
}

// NewSplitter writes what the job wrote to own, byte for byte, and Takt's
// notes to notes, each on a line of its own where both go to one place.
func NewSplitter(own, notes io.Writer) *Splitter {
	return &Splitter{own: own, notes: notes, last: '\n', noted: '\n'}
}

func (s *Splitter) Write(p []byte) (int, error) {
	data := p
	if len(s.held) > 0 {
		data = append(s.held, p...)
		s.held = nil
	}
	for len(data) > 0 {
		i := bytes.Index(data, []byte(lead))
		if i < 0 {
			keep := partialLead(data)
			if err := s.emit(data[:len(data)-keep]); err != nil {
				return 0, err
			}
			s.held = bytes.Clone(data[len(data)-keep:])
			break
		}
		if err := s.emit(data[:i]); err != nil {
			return 0, err
		}
		data = data[i:]
		if len(data) < markLen {
			s.held = bytes.Clone(data)
			break
		}
		switch string(data[:markLen]) {
		case opens:
			s.note++
		case closes:
			s.note = max(s.note-1, 0)
		case PrepareStart:
			s.prepare = true
		case PrepareEnd:
			s.note, s.prepare = 0, false
		default: // the job's own
			if err := s.emit(data[:1]); err != nil {
				return 0, err
			}
			data = data[1:]
			continue
		}
		data = data[markLen:]
	}
	return len(p), nil
}

// PartialMark is how many bytes at the end of b may start a mark whose rest
// is still to come.
func PartialMark(b []byte) int {
	for n := min(markLen-1, len(b)); n > 0; n-- {
		for _, m := range []string{opens, closes, PrepareStart, PrepareEnd} {
			if string(b[len(b)-n:]) == m[:n] {
				return n
			}
		}
	}
	return 0
}

// partialLead is how many bytes at the end of b may start a mark.
func partialLead(b []byte) int {
	for n := min(len(lead)-1, len(b)); n > 0; n-- {
		if string(b[len(b)-n:]) == lead[:n] {
			return n
		}
	}
	return 0
}

func (s *Splitter) emit(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	if s.note == 0 && !s.prepare {
		if s.noted != '\n' { // a note without an end of line
			if _, err := io.WriteString(s.notes, "\n"); err != nil {
				return err
			}
			s.noted = '\n'
		}
		s.last = b[len(b)-1]
		_, err := s.own.Write(b)
		return err
	}
	if s.last == '\n' {
		if b[0] == '\n' && s.note > 0 {
			b = b[1:] // it asked for a line of its own, and has one
		}
	} else if b[0] != '\n' && s.noted == '\n' {
		if _, err := io.WriteString(s.notes, "\n"); err != nil {
			return err
		}
	}
	if len(b) == 0 {
		return nil
	}
	s.last, s.noted = b[len(b)-1], b[len(b)-1]
	_, err := s.notes.Write(b)
	return err
}

// Flush writes what was held back: the log ended with it.
func (s *Splitter) Flush() error {
	held := s.held
	s.held = nil
	return s.emit(held)
}

// Split writes a whole log's two parts to own and notes.
func Split(log string, own, notes io.Writer) error {
	s := NewSplitter(own, notes)
	if _, err := io.WriteString(s, log); err != nil {
		return err
	}
	return s.Flush()
}

// Plain is the whole log for a reader: the job's output and Takt's notes,
// without the marks.
func Plain(log string) string {
	if !strings.Contains(log, "\x1b") {
		return log
	}
	var b strings.Builder
	_ = Split(log, &b, &b)
	return b.String()
}
