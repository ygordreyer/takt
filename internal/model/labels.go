package model

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

var labelRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

// ParseLabels reads labels, each of which may be several separated by
// commas, into a sorted list without duplicates.
func ParseLabels(in ...string) ([]string, error) {
	var out []string
	for _, s := range in {
		for _, l := range strings.Split(s, ",") {
			if l = strings.ToLower(strings.TrimSpace(l)); l == "" {
				continue
			}
			if !labelRe.MatchString(l) {
				return nil, fmt.Errorf("label %q: use letters, digits, dots, dashes and underscores", l)
			}
			out = append(out, l)
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// LabelsRefused says why a machine that accepts only accept takes no job
// labelled labels, or "" when it takes it. A machine without a list takes
// every job; one with a list takes no job that says nothing of itself.
func LabelsRefused(accept, labels []string) string {
	if len(accept) == 0 {
		return ""
	}
	only := "accepts only jobs labelled " + strings.Join(accept, ", ")
	if len(labels) == 0 {
		return only + ", and this one has no label"
	}
	for _, l := range labels {
		if !slices.Contains(accept, l) {
			return only + ", and this one is labelled " + strings.Join(labels, ", ")
		}
	}
	return ""
}

// RefusesLabels says why m takes no job labelled labels, or "". One with a
// list whose worker can't check it takes no job at all. A job's own VM runs
// that job only, and its host took it.
func (m Machine) RefusesLabels(labels []string) string {
	if m.EphemeralJob != "" {
		return ""
	}
	if len(m.AcceptLabels) > 0 && !m.ChecksLabels {
		return "accepts only jobs labelled " + strings.Join(m.AcceptLabels, ", ") + ", and its Takt is too old to check that itself; update it there"
	}
	return LabelsRefused(m.AcceptLabels, labels)
}
