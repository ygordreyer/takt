package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"takt.now/takt/internal/config"
	"takt.now/takt/internal/coord"
	"takt.now/takt/internal/model"
)

// SubmitCommand is the hidden takt subcommand a long-running MCP server
// hands a submit to once an update has installed a newer takt: the
// installed build reads takt.yml and ships the project, not the server's
// old code, which would silently drop keys it doesn't know. It reads a
// submitRequest on stdin and writes a submitResponse on stdout; both are
// JSON a newer build must keep reading and writing.
const SubmitCommand = "mcp-submit"

type submitRequest struct {
	Input     SubmitInput `json:"input"`
	Requester string      `json:"requester"`
}

type submitResponse struct {
	Job   model.Job `json:"job"`
	Notes []string  `json:"notes,omitempty"`
	Error string    `json:"error,omitempty"`
}

// errNoInstalledSubmit is a submit the installed takt couldn't take at all
// (it didn't start, or is a build without SubmitCommand): nothing was
// queued, so the server's own build submits instead.
var errNoInstalledSubmit = errors.New("the installed takt didn't take the submit")

// build is the takt executable an MCP server started from, so it notices
// an update replacing it on disk while the agent session keeps it running.
type build struct {
	path string
	info os.FileInfo
}

func startedBuild() *build {
	path, err := os.Executable()
	if err != nil {
		return nil
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil
	}
	return &build{path: path, info: info}
}

// replaced returns the takt now at the path this server started from when
// it is no longer the same file: an update installed a new build there.
// A path with nothing at it keeps the server's own build.
func (b *build) replaced() (string, bool) {
	if b == nil {
		return "", false
	}
	now, err := os.Stat(b.path)
	if err != nil || now.IsDir() {
		return "", false
	}
	return b.path, changedFile(b.info, now)
}

// changedFile reports whether now is another file than was, or was written
// since: an install renames a new file into place (another inode), copies
// over it (a new mtime or size) or, on Windows, moves the running one aside.
func changedFile(was, now os.FileInfo) bool {
	return !os.SameFile(was, now) || !now.ModTime().Equal(was.ModTime()) || now.Size() != was.Size()
}

// submitThrough hands a submit to the takt at exe, a fresh process of the
// installed build, and returns the job it queued and its notes.
func submitThrough(ctx context.Context, exe string, in SubmitInput, requester string) (model.Job, []string, error) {
	body, err := json.Marshal(submitRequest{Input: in, Requester: requester})
	if err != nil {
		return model.Job{}, nil, err
	}
	cmd := exec.CommandContext(ctx, exe, SubmitCommand)
	cmd.Stdin = bytes.NewReader(body)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := cmd.Run()
	var out submitResponse
	if jerr := json.Unmarshal(stdout.Bytes(), &out); jerr != nil {
		msg := strings.TrimSpace(stderr.String())
		var exitErr *exec.ExitError
		if runErr != nil && !errors.As(runErr, &exitErr) {
			return model.Job{}, nil, fmt.Errorf("%w: %v", errNoInstalledSubmit, runErr)
		}
		if strings.Contains(msg, fmt.Sprintf("unknown command %q", SubmitCommand)) {
			return model.Job{}, nil, fmt.Errorf("%w: it has no %s", errNoInstalledSubmit, SubmitCommand)
		}
		if msg == "" {
			msg = fmt.Sprint(runErr)
		}
		return model.Job{}, nil, fmt.Errorf("the installed takt at %s failed the submit: %s", exe, firstLine(msg))
	}
	if out.Error != "" {
		return out.Job, out.Notes, errors.New(out.Error)
	}
	return out.Job, out.Notes, nil
}

// SubmitFromStdin is SubmitCommand: one submit, from a submitRequest on
// stdin to a submitResponse on stdout.
func SubmitFromStdin(ctx context.Context, stateDir string, stdin io.Reader, stdout io.Writer) error {
	var req submitRequest
	if err := json.NewDecoder(stdin).Decode(&req); err != nil {
		return fmt.Errorf("%s reads a submit request on stdin: %w", SubmitCommand, err)
	}
	client := coord.NewClient(stateDir)
	j, notes, err := submitJob(ctx, client, req.Input, req.Requester)
	if note := versionNote(client); note != "" {
		notes = append(notes, note)
	}
	out := submitResponse{Job: j, Notes: notes}
	if err != nil {
		out.Error = err.Error()
	}
	return json.NewEncoder(stdout).Encode(out)
}

// submitJob does a submit's work in this build: the takt.yml job it names,
// the project shipped to run anywhere, the job queued. Its notes are what
// the CLI would print on stderr (takt.yml keys this build ignores, a job
// that runs here instead), for the tool result.
func submitJob(ctx context.Context, client *coord.Client, in SubmitInput, requester string) (model.Job, []string, error) {
	named, notes, err := resolveJob(&in)
	if err != nil {
		return model.Job{}, notes, err
	}
	prio, err := model.ParsePriority(in.Priority)
	if err != nil {
		return model.Job{}, notes, err
	}
	if i := slices.Index(in.Features, "local"); i >= 0 {
		in.Features = slices.Delete(slices.Clone(in.Features), i, i+1)
		in.Here = true
		notes = append(notes, "features: local is now here: true; it still works for now")
	}
	if in.WorkDir == "" {
		in.WorkDir, err = os.Getwd()
		if err != nil {
			return model.Job{}, notes, err
		}
	}
	seats, err := model.ParseSeats(in.Seats...)
	if err != nil {
		return model.Job{}, notes, err
	}
	project := coord.ProjectOf(in.WorkDir)
	job := model.Job{
		Isolation:   in.Isolation,
		Rerun:       in.Rerun,
		Labels:      in.Labels,
		Seats:       seats,
		Command:     in.Command,
		WorkDir:     in.WorkDir,
		Env:         in.Env,
		Artifacts:   in.Artifacts,
		WithDirs:    in.With,
		Kind:        in.Name,
		Project:     project,
		RequestedBy: requester,
		Priority:    prio,
		GroupID:     in.GroupID,
		NoCache:     in.NoCache,
		TimeoutSec:  in.TimeoutSec,
		Here:        in.Here,
		// It returns while the job may still be queued, and the agent
		// waits later: a job without a waiter mustn't count as abandoned.
		Detached: true,
		Needs: model.Needs{
			Cores:    in.Cores,
			MemMB:    in.MemMB,
			GPUMemMB: in.GPUMemMB,
			Features: in.Features,
		},
	}
	if named != nil {
		named.Apply(&job)
	}
	var aliased bool
	job.Needs.Features, aliased = model.CanonicalFeatures(job.Needs.Features)
	if aliased {
		notes = append(notes, model.GPUAliasNote)
	}
	if err := job.ResolveExecution(); err != nil {
		return model.Job{}, notes, err
	}
	if hint := coord.HereHint(job); hint != "" {
		notes = append(notes, hint)
	}
	if !job.Here {
		shipCtx, shipped := coord.WithNotes(ctx)
		err := client.Ship(shipCtx, &job)
		notes = appendNew(notes, shipped.Lines()...)
		if err != nil {
			return model.Job{}, notes, err
		}
	}
	// A --here job gets the session's display, bus and compositor (the MCP
	// server runs in the agent's session and has them).
	job.TakeHereSession(os.LookupEnv)
	j, err := client.Submit(ctx, job)
	if err == nil && j.AttachedTo != "" {
		notes = append(notes, j.Reason+" (no_cache runs it afresh)")
	}
	return j, notes, err
}

// resolveJob finds the takt.yml job a submit names, from work_dir (else
// the server's directory), and takes its priority unless one was given.
// A submit gives a command or a job, never both. Its notes are the config's
// warnings, such as keys this build doesn't read.
func resolveJob(in *SubmitInput) (*config.Job, []string, error) {
	if in.Job == "" {
		if strings.TrimSpace(in.Command) == "" {
			return nil, nil, fmt.Errorf("give a command, or job: the name of a job in the project's takt.yml")
		}
		return nil, nil, nil
	}
	if in.Command != "" {
		return nil, nil, fmt.Errorf("give command or job, not both (job %s runs the command takt.yml gives it)", in.Job)
	}
	dir := in.WorkDir
	if dir == "" {
		dir, _ = os.Getwd()
		in.WorkDir = dir
	}
	cfg, _, err := config.FindAndLoad(dir)
	if err != nil {
		return nil, nil, err
	}
	var notes []string
	if cfg != nil {
		notes = append(notes, cfg.Warnings...)
	}
	j, ok := cfg.Job(in.Job)
	if !ok {
		if names := cfg.JobNames(); len(names) > 0 {
			return nil, notes, fmt.Errorf("no job %q in takt.yml (jobs: %s)", in.Job, strings.Join(names, ", "))
		}
		return nil, notes, fmt.Errorf("no job %q: %s has no takt.yml with jobs", in.Job, dir)
	}
	if in.Priority == "" {
		in.Priority = j.Priority
	}
	return &j, notes, nil
}

const versionNotePrefix = "Version mismatch:"

// versionNote is one line when the coordinator runs another takt than this
// process, "" when they match or nothing was asked of it yet.
func versionNote(client *coord.Client) string {
	v, seen := client.CoordinatorVersion()
	if !seen || v == "" || v == model.BuildVersion {
		return ""
	}
	return fmt.Sprintf(versionNotePrefix+" the coordinator runs takt %s and this takt mcp server runs %s. Jobs still run; if a call fails over it, tell the user Takt needs updating. Never restart Takt's services or run the work in your session instead.", v, model.BuildVersion)
}

// versionMiddleware adds versionNote to a tool result, where the agent
// reads it (the client's own warning goes to the server's stderr, which no
// one sees), once per connection: a deploy lasts minutes, and the note
// on every answer meanwhile only buries the answers. A note an installed
// takt's submit gave is said once too.
func versionMiddleware(client *coord.Client) mcp.Middleware {
	var mu sync.Mutex
	said := map[string]bool{}
	first := func(note string) bool {
		mu.Lock()
		defer mu.Unlock()
		if said[note] {
			return false
		}
		said[note] = true
		return true
	}
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			res, err := next(ctx, method, req)
			if tr, ok := res.(*mcp.CallToolResult); ok && err == nil && tr != nil {
				kept := tr.Content[:0]
				for _, c := range tr.Content {
					if t, ok := c.(*mcp.TextContent); ok && isVersionNote(t.Text) && !first(t.Text) {
						continue
					}
					kept = append(kept, c)
				}
				tr.Content = kept
				if note := versionNote(client); note != "" && first(note) {
					tr.Content = append(tr.Content, &mcp.TextContent{Text: note})
				}
			}
			return res, err
		}
	}
}

// isVersionNote says whether a result's text is a versionNote, as is or
// as withNotes passes one on.
func isVersionNote(text string) bool {
	return strings.HasPrefix(strings.TrimPrefix(text, "takt: "), versionNotePrefix)
}

// withNotes adds a submit's notes to its tool result, one text each.
func withNotes(res *mcp.CallToolResult, notes []string) *mcp.CallToolResult {
	for _, n := range appendNew(nil, notes...) {
		if !strings.HasPrefix(n, "takt: ") {
			n = "takt: " + n
		}
		res.Content = append(res.Content, &mcp.TextContent{Text: n})
	}
	return res
}

// appendNew appends the lines list doesn't have yet.
func appendNew(list []string, lines ...string) []string {
	for _, l := range lines {
		dup := false
		for _, have := range list {
			dup = dup || have == l
		}
		if !dup {
			list = append(list, l)
		}
	}
	return list
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
