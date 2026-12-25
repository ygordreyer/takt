package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/paths"
)

// The labels of the jobs this machine takes (takt machine set M
// --accept-labels). The coordinator sends no other job here; the worker
// keeps the list itself, on disk, and refuses one that comes anyway before
// it reads any of it.

func acceptLabelsPath() string { return filepath.Join(paths.StateDir(), "accept-labels.json") }

// acceptLabels reads the list. One that can't be read is an error, never
// an open door.
func acceptLabels() ([]string, error) {
	raw, err := os.ReadFile(acceptLabelsPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	var list []string
	if err == nil {
		err = json.Unmarshal(raw, &list)
	}
	if err != nil {
		return nil, fmt.Errorf("the labels this machine accepts: %w", err)
	}
	return list, nil
}

func setAcceptLabels(labels []string) error {
	labels, err := model.ParseLabels(labels...)
	if err != nil {
		return err
	}
	p := acceptLabelsPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	raw, _ := json.Marshal(labels)
	f, err := os.CreateTemp(filepath.Dir(p), ".accept-labels-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(raw)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), p); err != nil {
		return err
	}
	syncDir(filepath.Dir(p))
	return nil
}

// LabelsRefused says why this machine takes no job labelled labels, or "".
func LabelsRefused(labels []string) string {
	accept, err := acceptLabels()
	if err != nil {
		return "can't tell which jobs it accepts: " + err.Error()
	}
	return model.LabelsRefused(accept, labels)
}

// labelledCall names the call that carries another one for a job, after the
// job's labels. A worker from before labels doesn't know it, so nothing of a
// job reaches one that can't check, whatever it said when it was last asked.
const labelledCall = "labelled"

// LabelledCall is call, made for a job with labels.
func LabelledCall(labels []string, call ...string) []string {
	return append([]string{labelledCall, strings.Join(labels, ",")}, call...)
}

type labelsKey struct{}

// checkLabels makes each call that brings something of a job here refuse one
// this machine doesn't accept before it reads its input. Such a call made
// without labels is one for a job without any.
func checkLabels(calls map[string]link.Command) {
	carried := []string{"start", "start-asking", "mirror-haves", "receive-bundle", "receive-snapshot", "fetch-canary", "windows-vm"}
	for _, name := range carried {
		run := calls[name]
		calls[name] = func(ctx context.Context, args []string, in io.Reader, out io.Writer) (any, error) {
			labels, _ := ctx.Value(labelsKey{}).([]string)
			stops := name == "windows-vm" && len(args) > 0 && args[0] == "stop"
			if why := LabelsRefused(labels); why != "" && !stops {
				return nil, errors.New("this machine " + why)
			}
			return run(ctx, args, in, out)
		}
	}
	calls[labelledCall] = func(ctx context.Context, args []string, in io.Reader, out io.Writer) (any, error) {
		if len(args) < 2 || !slices.Contains(carried, args[1]) || calls[args[1]] == nil {
			return nil, errArgs
		}
		labels, err := model.ParseLabels(args[0])
		if err != nil {
			return nil, err
		}
		return calls[args[1]](context.WithValue(ctx, labelsKey{}, labels), args[2:], in, out)
	}
}
