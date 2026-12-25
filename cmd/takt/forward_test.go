package main

import (
	"testing"

	"takt.now/takt/internal/model"
)

func TestAForwardedRunIsAJobOfItsOwn(t *testing.T) {
	if !runsInOuterJob(model.Job{}, true) || runsInOuterJob(model.Job{ForwardPorts: []int{3000}}, true) {
		t.Fatal("a run with --forward inside a job must be a job of its own")
	}
}
