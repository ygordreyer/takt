package coord

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/gitship"
	"takt.now/takt/internal/model"
)

// The snapshot SHA is the code's identity: two checkouts share a run only
// when their working trees, uncommitted and untracked files included, are
// the same; and they do then, whenever each was snapshotted.
func TestDedupeKeyFollowsEachCheckoutsWorkingTree(t *testing.T) {
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "repo")
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.MkdirAll(repo, 0o755)
	git(repo, "init", "-q")
	write(filepath.Join(repo, "render.sh"), "v1\n")
	git(repo, "add", "render.sh")
	git(repo, "commit", "-q", "--no-gpg-sign", "-m", "initial")
	a, b := filepath.Join(tmp, "agent-a"), filepath.Join(tmp, "agent-b")
	git(repo, "worktree", "add", "-q", "--detach", a)
	git(repo, "worktree", "add", "-q", "--detach", b)

	key := func(checkout string) string {
		t.Helper()
		sha, err := gitship.SnapshotCommit(checkout)
		if err != nil {
			t.Fatal(err)
		}
		return dedupeKey(model.Job{Command: "script/render", GitCommit: sha, WorkDir: checkout, Artifacts: []string{"gallery/sheets-x/tiles/*"}})
	}

	if ka, kb := key(a), key(b); ka == "" || ka != kb {
		t.Fatalf("two clean checkouts of one commit: %q, %q", ka, kb)
	}

	// An uncommitted edit in one is other code.
	write(filepath.Join(a, "render.sh"), "v2\n")
	if key(a) == key(b) {
		t.Fatal("an uncommitted edit kept the key")
	}
	// The same edit in both, and the same untracked file, is the same
	// code again, though snapshotted seconds apart.
	write(filepath.Join(a, "tiles.go"), "package tiles\n")
	ka := key(a)
	time.Sleep(1100 * time.Millisecond)
	write(filepath.Join(b, "render.sh"), "v2\n")
	write(filepath.Join(b, "tiles.go"), "package tiles\n")
	if kb := key(b); ka != kb {
		t.Fatalf("identical working trees: %q, %q", ka, kb)
	}
	// An untracked file only one has is other code.
	write(filepath.Join(b, "extra.go"), "package tiles\n")
	if key(a) == key(b) {
		t.Fatal("an untracked file kept the key")
	}
	// An untracked file in one, and the same content uncommitted in the other.
	_ = os.Remove(filepath.Join(b, "extra.go"))
	write(filepath.Join(b, "tiles.go"), "package tiles // b\n")
	if key(a) == key(b) {
		t.Fatal("different untracked content kept the key")
	}
}

// The same code run another way is another run.
func TestDedupeKeyCoversHowItRuns(t *testing.T) {
	base := model.Job{Command: "script/render", GitCommit: "abc", WorkDir: "/w/a", SnapshotRef: "refs/takt/snap-1", Artifacts: []string{"out/*.png", "gallery/*"}}
	k := dedupeKey(base)
	if k == "" {
		t.Fatal("no key")
	}
	same := base
	same.WorkDir, same.SnapshotRef = "/w/b", "refs/takt/snap-2"
	same.Artifacts = []string{"gallery/*", "out/*.png"}
	if dedupeKey(same) != k {
		t.Fatal("another checkout of the same code, with the same artifact patterns in another order, is another run")
	}
	for name, change := range map[string]func(*model.Job){
		"artifact patterns": func(j *model.Job) { j.Artifacts = []string{"gallery/*"} },
		"no artifacts":      func(j *model.Job) { j.Artifacts = nil },
		"subdirectory":      func(j *model.Job) { j.WorkSubdir = "app" },
		"code":              func(j *model.Job) { j.GitCommit = "def" },
		"env":               func(j *model.Job) { j.Env = []string{"A=1"} },
	} {
		j := base
		change(&j)
		if dedupeKey(j) == k {
			t.Errorf("another %s kept the key", name)
		}
	}
	if here := base; true {
		here.Here = true
		if dedupeKey(here) != "" {
			t.Error("a --here job, which runs in its own directory, shares a run")
		}
	}
}

// attachTestCoordinator serves a coordinator whose artifacts wait for
// their client (keep) or that writes them itself, and a job already running.
func attachTestCoordinator(t *testing.T, keep bool) (*Coordinator, *Client, model.Job, context.Context) {
	t.Helper()
	stateDir := socketDir(t)
	c, err := New(Config{StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	c.alwaysKeepArtifacts = keep
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = c.ServeUnix(ctx) }()
	time.Sleep(100 * time.Millisecond)

	orig := renderJob(t.TempDir())
	orig.ID = "20261201-233006-00aa2415"
	orig.State = model.StateRunning
	orig.Machine = "workstation"
	orig.CreatedAt, orig.StartedAt = time.Now(), time.Now()
	orig.LogPath = filepath.Join(stateDir, "logs", orig.ID+".log")
	orig.DedupeKey = dedupeKey(orig)
	if err := c.store.SaveJob(orig); err != nil {
		t.Fatal(err)
	}
	return c, NewClient(stateDir), orig, ctx
}

func renderJob(checkout string) model.Job {
	return model.Job{
		Command: "script/render-sheet", GitCommit: "snap-b186", SnapshotRef: "refs/takt/snap-1", RepoID: "fastframe",
		WorkDir: checkout, Artifacts: []string{"gallery/sheets-x/tiles/*"}, Kind: "render",
		Priority: model.PriorityCheck, Needs: model.Needs{Cores: 1, MemMB: 128},
	}
}

func readTile(t *testing.T, checkout string) string {
	t.Helper()
	b, _ := os.ReadFile(filepath.Join(checkout, "gallery", "sheets-x", "tiles", "a.png"))
	return string(b)
}

// The incident: a job from another worktree attached to an identical run,
// and the renders landed only in the first one's checkout. Each attached
// job now gets them in its own checkout, from its own client, whether it
// waits, is detached and fetched later, or attached once the run's
// artifacts were already back.
func TestAttachedJobsGetTheArtifactsInTheirOwnCheckout(t *testing.T) {
	c, client, orig, ctx := attachTestCoordinator(t, true)

	waitingDir, detachedDir := t.TempDir(), t.TempDir()
	waiting, err := client.Submit(ctx, renderJob(waitingDir))
	if err != nil {
		t.Fatal(err)
	}
	if waiting.AttachedTo != orig.ID {
		t.Fatalf("an identical job didn't attach: %+v", waiting)
	}
	want := "identical to job " + orig.ID + ", submitted from " + orig.WorkDir + "; sharing its result and artifacts"
	if waiting.Reason != want {
		t.Fatalf("reason %q, want %q", waiting.Reason, want)
	}
	if strings.Contains(waiting.Reason, "—") {
		t.Fatal("an em dash in the reason")
	}
	dj := renderJob(detachedDir)
	dj.Detached = true
	detached, err := client.Submit(ctx, dj)
	if err != nil || detached.AttachedTo != orig.ID {
		t.Fatalf("detached: %+v %v", detached, err)
	}

	// Other artifact patterns, or another subdirectory, are another run.
	other := renderJob(t.TempDir())
	other.Artifacts = []string{"gallery/sheets-y/tiles/*"}
	if o, err := client.Submit(ctx, other); err != nil || o.AttachedTo != "" {
		t.Fatalf("other artifact patterns attached: %+v %v", o, err)
	} else {
		_ = client.Cancel(ctx, o.ID)
	}
	sub := renderJob(t.TempDir())
	sub.WorkSubdir = "app"
	if o, err := client.Submit(ctx, sub); err != nil || o.AttachedTo != "" {
		t.Fatalf("another subdirectory attached: %+v %v", o, err)
	} else {
		_ = client.Cancel(ctx, o.ID)
	}

	// The status names whose run a queued or running attached job shares,
	// and it reserves nothing on that machine.
	if st, err := c.Status(); err == nil {
		for _, r := range st.Running {
			if r.ID == waiting.ID && r.AttachedTo != orig.ID {
				t.Fatalf("status: %+v", r)
			}
		}
	}

	// The run ends; its artifacts came back, and one more identical job
	// attaches while they did (the original is still running).
	archive := artifactsFile(t, map[string]string{"gallery/sheets-x/tiles/a.png": "tile-a"})
	if _, err := c.keepArtifacts(orig.ID, archive); err != nil {
		t.Fatal(err)
	}
	lateDir := t.TempDir()
	late, err := client.Submit(ctx, renderJob(lateDir))
	if err != nil || late.AttachedTo != orig.ID {
		t.Fatalf("late: %+v %v", late, err)
	}

	waited := make(chan model.Job, 1)
	go func() {
		j, _ := client.Wait(ctx, waiting.ID)
		waited <- j
	}()
	time.Sleep(50 * time.Millisecond)
	c.finishJobSharing(orig.ID, model.StateDone, 0, 100, 1, 1, "", "", model.Machine{Name: "workstation"}, archive)

	// The waiting client: the result, then the artifacts in its checkout.
	var done model.Job
	select {
	case done = <-waited:
	case <-time.After(5 * time.Second):
		t.Fatal("the attached job never ended")
	}
	if done.State != model.StateDone || done.ExitCode != 0 || done.Machine != "workstation" {
		t.Fatalf("attached job ended %+v", done)
	}
	if w, err := client.DeliverArtifacts(ctx, done); err != nil || len(w) != 1 || readTile(t, waitingDir) != "tile-a" {
		t.Fatalf("waiting job's artifacts: %q %v", w, err)
	}

	// The original's client takes its own copy.
	if w, err := client.DeliverArtifacts(ctx, orig); err != nil || len(w) != 1 || readTile(t, orig.WorkDir) != "tile-a" {
		t.Fatalf("original's artifacts: %q %v", w, err)
	}

	// Later, takt artifacts <id> for the detached one, and the one that
	// attached late: each still has its own.
	for _, j := range []model.Job{detached, late} {
		got, err := client.Wait(ctx, j.ID)
		if err != nil || got.State != model.StateDone {
			t.Fatalf("%s: %+v %v", j.ID, got, err)
		}
		if w, err := client.DeliverArtifacts(ctx, got); err != nil || len(w) != 1 {
			t.Fatalf("%s's artifacts: %q %v", j.ID, w, err)
		}
		if readTile(t, got.WorkDir) != "tile-a" {
			t.Fatalf("%s's checkout has no tile", j.ID)
		}
	}
	if _, err := os.Stat(c.artifactPath(detached.ID)); err == nil {
		t.Fatal("a delivered copy stayed")
	}
}

// A coordinator that runs as the submitter writes an attached job's
// artifacts into that job's own checkout itself.
func TestPerUserCoordinatorWritesAnAttachedJobsArtifacts(t *testing.T) {
	c, client, orig, ctx := attachTestCoordinator(t, false)
	dir := t.TempDir()
	aj, err := client.Submit(ctx, renderJob(dir))
	if err != nil || aj.AttachedTo != orig.ID {
		t.Fatalf("%+v %v", aj, err)
	}
	c.finishJobSharing(orig.ID, model.StateDone, 0, 100, 1, 1, "", "", model.Machine{Name: "workstation"},
		artifactsFile(t, map[string]string{"gallery/sheets-x/tiles/a.png": "tile-a"}))
	if readTile(t, dir) != "tile-a" {
		t.Fatal("the attached job's checkout has no tile")
	}
	if readTile(t, orig.WorkDir) != "" {
		t.Fatal("sharing wrote into the original's checkout")
	}
}

// When the job others attached to is cancelled (its submitter went away),
// they still get a run: the first runs on its own and the rest attach to it.
func TestCancellingTheSharedJobRunsAnAttachedOne(t *testing.T) {
	c, client, orig, ctx := attachTestCoordinator(t, true)
	first, err := client.Submit(ctx, renderJob(t.TempDir()))
	if err != nil || first.AttachedTo != orig.ID {
		t.Fatalf("%+v %v", first, err)
	}
	second, err := client.Submit(ctx, renderJob(t.TempDir()))
	if err != nil || second.AttachedTo != orig.ID {
		t.Fatalf("%+v %v", second, err)
	}
	if err := c.Cancel(orig.ID, "orphan: submitter pid 4242 exited"); err != nil {
		t.Fatal(err)
	}
	lead, _, _ := c.store.GetJob(first.ID)
	if lead.AttachedTo != "" || lead.State.Terminal() || lead.LogPath == orig.LogPath {
		t.Fatalf("the first attached job doesn't run on its own: %+v", lead)
	}
	rest, _, _ := c.store.GetJob(second.ID)
	if rest.AttachedTo != first.ID || rest.State.Terminal() {
		t.Fatalf("the second doesn't share the first's run: %+v", rest)
	}
	_ = client.Cancel(ctx, second.ID)
	_ = client.Cancel(ctx, first.ID)
}

// A machine default sits outside the snapshot, so two jobs share a run only
// when their defaults agree; a project's own container is in the snapshot.
func TestDedupeKeyFollowsTheMachineDefault(t *testing.T) {
	job := func(c *model.Container) model.Job {
		return model.Job{Command: "make test", GitCommit: "abc", Container: c}
	}
	nix := &model.Container{Source: "/etc/takt/devcontainer.json", Image: "nixos/nix"}
	alpine := &model.Container{Source: "/etc/takt/devcontainer.json", Image: "alpine"}
	if dedupeKey(job(nix)) == dedupeKey(job(alpine)) {
		t.Fatal("jobs with different machine defaults share a run")
	}
	if dedupeKey(job(nix)) != dedupeKey(job(&model.Container{Source: "/etc/takt/devcontainer.json", Image: "nixos/nix"})) {
		t.Fatal("jobs with the same machine default don't share a run")
	}
	// A Windows submitter's default, read by a coordinator on any OS.
	winNix := &model.Container{Source: "C:/Users/alice/AppData/Roaming/takt/devcontainer.json", Image: "nixos/nix"}
	winAlpine := &model.Container{Source: "C:/Users/alice/AppData/Roaming/takt/devcontainer.json", Image: "alpine"}
	if dedupeKey(job(winNix)) == dedupeKey(job(winAlpine)) {
		t.Fatal("jobs with different Windows machine defaults share a run")
	}
	project := &model.Container{Source: ".devcontainer/devcontainer.json", Image: "alpine"}
	if dedupeKey(job(project)) != dedupeKey(job(nil)) {
		t.Fatal("a project's container changed the key, though the snapshot already holds it")
	}
}
