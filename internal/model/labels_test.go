package model

import (
	"slices"
	"testing"
)

func TestLabelsRefused(t *testing.T) {
	for _, tc := range []struct {
		accept, labels []string
		takes          bool
	}{
		{nil, nil, true},
		{nil, []string{"work"}, true},
		{[]string{"work"}, []string{"work"}, true},
		{[]string{"personal", "work"}, []string{"work"}, true},
		{[]string{"work"}, nil, false},
		{[]string{"work"}, []string{"personal"}, false},
		{[]string{"work"}, []string{"personal", "work"}, false},
	} {
		if got := LabelsRefused(tc.accept, tc.labels) == ""; got != tc.takes {
			t.Errorf("accepts %v, labelled %v: takes it %v", tc.accept, tc.labels, got)
		}
	}
	if (Machine{AcceptLabels: []string{"work"}, EphemeralJob: "j"}).RefusesLabels(nil) != "" {
		t.Error("a job's own VM refused its job")
	}
}

func TestParseLabels(t *testing.T) {
	got, err := ParseLabels("Work, personal", "work", "")
	if err != nil || !slices.Equal(got, []string{"personal", "work"}) {
		t.Fatal(got, err)
	}
	if _, err := ParseLabels("a b"); err == nil {
		t.Fatal("a label with a space")
	}
}
