package config

import (
	"path/filepath"
	"reflect"
	"testing"

	"takt.now/takt/internal/model"
)

func TestYAMLRerunLabelsAndSeats(t *testing.T) {
	dir := writeFiles(t, map[string]string{"takt.yml": `
jobs:
  publish:
    run: bin/publish
    rerun: before-start
    labels: [work, release]
    seats: unity=1
`})
	cfg, err := LoadYAML(filepath.Join(dir, "takt.yml"))
	if err != nil {
		t.Fatal(err)
	}
	nj, _ := cfg.Job("publish")
	j := model.Job{Labels: []string{"nightly"}}
	nj.Apply(&j)
	if j.Rerun != model.RerunBeforeStart || !reflect.DeepEqual(j.Labels, []string{"nightly", "work", "release"}) || j.Seats["unity"] != 1 {
		t.Errorf("rerun %q, labels %v, seats %v", j.Rerun, j.Labels, j.Seats)
	}
	for _, bad := range []string{"rerun: twice", "labels: a b", "seats: unity=0"} {
		dir := writeFiles(t, map[string]string{"takt.yml": "jobs:\n  x:\n    run: y\n    " + bad + "\n"})
		if _, err := LoadYAML(filepath.Join(dir, "takt.yml")); err == nil {
			t.Errorf("%s was taken", bad)
		}
	}
}
