package joblog

import (
	"bytes"
	"fmt"
	"io"
	"testing"
)

// What a job wrote comes back byte for byte, wherever Takt's notes fell in
// it and however the stream was cut.
func TestSplitGivesTheJobsBytesBack(t *testing.T) {
	var log bytes.Buffer
	notes := Notes(&log)
	fmt.Fprintf(notes, "takt: pulling image\n")
	fmt.Fprint(&log, "one\ntwo without")
	fmt.Fprintf(notes, "\ntakt: the link dropped\n")
	fmt.Fprint(&log, " a break\n\n\x1b[31mred\x1b[0m \x1b_other\x1b\\ \x1b_takt? \x00\xff")
	fmt.Fprint(&log, PrepareStart+"npm install\n")
	fmt.Fprintln(notes, "takt: short of memory")
	fmt.Fprint(&log, "installed"+PrepareEnd+"last\x1b_ta")
	const own = "one\ntwo without a break\n\n\x1b[31mred\x1b[0m \x1b_other\x1b\\ \x1b_takt? \x00\xfflast\x1b_ta"
	const said = "takt: pulling image\n\ntakt: the link dropped\n\nnpm install\ntakt: short of memory\ninstalled\n"
	for size := 1; size <= log.Len(); size++ {
		var out, err bytes.Buffer
		s := NewSplitter(&out, &err)
		for rest := log.Bytes(); len(rest) > 0; {
			n := min(size, len(rest))
			if w, e := s.Write(rest[:n]); w != n || e != nil {
				t.Fatalf("Write = %d, %v; want %d", w, e, n)
			}
			rest = rest[n:]
		}
		_ = s.Flush()
		if out.String() != own {
			t.Fatalf("cut every %d bytes, the job's output is\n%q, want\n%q", size, out.String(), own)
		}
		if err.String() != said {
			t.Fatalf("cut every %d bytes, Takt's notes are\n%q, want\n%q", size, err.String(), said)
		}
	}
}

func TestPrepareEndClosesWhatAKilledRunLeftOpen(t *testing.T) {
	var out, err bytes.Buffer
	_ = Split(PrepareStart+"half"+opens+"a no"+PrepareEnd+"hello\n", &out, &err)
	if out.String() != "hello\n" {
		t.Errorf("the next attempt's output is %q", out.String())
	}
}

func TestPlainKeepsEveryNoteOnItsLine(t *testing.T) {
	var log bytes.Buffer
	fmt.Fprint(&log, "a\nb")
	fmt.Fprint(Notes(&log), "\ntakt: x\n")
	fmt.Fprint(&log, "c\n")
	fmt.Fprint(Notes(&log), "\ntakt: y\n")
	if got, want := Plain(log.String()), "a\nb\ntakt: x\nc\ntakt: y\n"; got != want {
		t.Errorf("Plain = %q, want %q", got, want)
	}
}

func TestNotesOfNotesAreMarkedOnce(t *testing.T) {
	var a, b bytes.Buffer
	fmt.Fprint(Notes(&a), "takt: x\n")
	fmt.Fprint(Notes(Notes(&b)), a.String())
	if a.String() != b.String() {
		t.Errorf("marked again: %q, want %q", b.String(), a.String())
	}
	if Own(Notes(&a)) != io.Writer(&a) || Notes(nil) != nil {
		t.Error("Own and Notes(nil)")
	}
}

// A note may land inside another that came from the worker in two parts.
func TestANoteInsideANoteLeavesNothingInTheJobsOutput(t *testing.T) {
	var log, out, err bytes.Buffer
	fmt.Fprint(&log, "one\n"+opens+"takt: short ")
	fmt.Fprint(Notes(&log), "\ntakt: the link dropped\n")
	fmt.Fprint(&log, "of memory\n"+closes+"two\n")
	_ = Split(log.String(), &out, &err)
	if out.String() != "one\ntwo\n" {
		t.Errorf("the job's output is %q", out.String())
	}
}
