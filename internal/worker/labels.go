package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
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

const labelsArg = "--labels="

// LabelsArg is how a call names the labels of the job it is for, as its
// last argument. A job without labels has none.
func LabelsArg(labels []string) []string {
	if len(labels) == 0 {
		return nil
	}
	return []string{labelsArg + strings.Join(labels, ",")}
}

// labelled wraps a call that brings something of a job here: it is refused
// before it reads its input when this machine doesn't accept that job.
func labelled(run link.Command) link.Command {
	return func(ctx context.Context, args []string, in io.Reader, out io.Writer) (any, error) {
		var labels []string
		if n := len(args); n > 0 && strings.HasPrefix(args[n-1], labelsArg) {
			var err error
			if labels, err = model.ParseLabels(strings.TrimPrefix(args[n-1], labelsArg)); err != nil {
				return nil, err
			}
			args = args[:n-1]
		}
		if why := LabelsRefused(labels); why != "" {
			return nil, errors.New("this machine " + why)
		}
		return run(ctx, args, in, out)
	}
}
