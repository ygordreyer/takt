package coord

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"takt.now/takt/internal/model"
)

// Labels say what a job is (work, personal), and a machine's accept list
// which of them it takes. The scheduler places a job only where every one
// of its labels is accepted (sched.refuseStatic), each step that sends
// something of a job checks again (admitted), the worker checks what
// arrives (worker/labels.go), and the client API tells a machine nothing of
// jobs it doesn't accept (mayKnow).

// refuseByLabels refuses a job no machine accepts, and returns the machines
// that do.
func refuseByLabels(machines []model.Machine, j model.Job) ([]model.Machine, error) {
	var takes []model.Machine
	var why []string
	for _, m := range machines {
		if w := m.RefusesLabels(j.Labels); w != "" {
			why = append(why, m.Name+" "+w)
			if j.PinMachine != "" && m.HasFeature("on:"+j.PinMachine) {
				return nil, errors.New(m.Name + " " + w)
			}
			continue
		}
		takes = append(takes, m)
	}
	if len(why) > 0 && len(takes) == 0 {
		return nil, fmt.Errorf("no machine takes this job: %s. Say what it is with --label, or change a machine's list with takt machine set MACHINE --accept-labels", strings.Join(why, "; "))
	}
	return takes, nil
}

// inheritLabels adds the labels of the jobs j was submitted inside. The
// client names those jobs and this looks their labels up, so a script in a
// job can't lose them.
func (c *Coordinator) inheritLabels(j *model.Job, machines []model.Machine) error {
	labels := j.Labels
	for _, id := range j.InsideJobs {
		outer, ok, err := c.store.GetJob(id)
		if err != nil {
			return err
		}
		if !ok && slices.ContainsFunc(machines, func(m model.Machine) bool { return len(m.AcceptLabels) > 0 }) {
			return fmt.Errorf("this runs inside job %s, which this coordinator doesn't know, so its labels can't be told and no machine may get it", id)
		}
		labels = append(labels[:len(labels):len(labels)], outer.Labels...)
	}
	var err error
	j.Labels, err = model.ParseLabels(labels...)
	return err
}

// admitted checks, right before something of j goes to m, that m accepts
// it: its list may have changed since the job was placed.
func (c *Coordinator) admitted(m model.Machine, j model.Job) error {
	cur, ok, err := c.store.GetMachine(m.Name)
	if err != nil {
		return err
	}
	if !ok {
		cur = m
	}
	if why := cur.RefusesLabels(j.Labels); why != "" {
		return errors.New(m.Name + " " + why)
	}
	return nil
}

// SetAcceptLabels sets which jobs a machine takes: none means every job.
// Jobs running there finish. The list counts at once here; the worker gets
// it now or when it connects.
func (c *Coordinator) SetAcceptLabels(name string, labels []string, from string) error {
	labels, err := model.ParseLabels(labels...)
	if err != nil {
		return err
	}
	m, ok, err := c.store.GetMachine(name)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("no machine named %q", name)
	}
	if m.EphemeralJob != "" {
		return fmt.Errorf("%s is a Windows job's own VM, which runs only that job", name)
	}
	if err := c.store.SetAcceptLabels(name, labels); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "takt: %s accepts %s, from %s\n", name, acceptWords(labels), from)
	c.sendAcceptLabels(name)
	c.triggerTick()
	return nil
}

func acceptWords(labels []string) string {
	if len(labels) == 0 {
		return "every job"
	}
	return "only jobs labelled " + strings.Join(labels, ", ")
}

// sendAcceptLabels tells name's worker its list, one send at a time, each
// read just before it goes. A machine whose list was never set here is told
// nothing: it may hold one from before (settleAcceptLabels).
func (c *Coordinator) sendAcceptLabels(name string) {
	mu, _ := c.labelSends.LoadOrStore(name, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	defer mu.(*sync.Mutex).Unlock()
	m, ok, _ := c.store.GetMachine(name)
	if !ok || !m.AcceptLabelsSet || m.EphemeralJob != "" || c.hub == nil || !c.hub.Connected(name) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := c.hub.Call(ctx, name, append([]string{"accept-labels"}, m.AcceptLabels...), nil, nil, nil); err != nil {
		fmt.Fprintf(os.Stderr, "takt: %s doesn't check labels itself yet: %v\n", name, err)
	}
}

// settleAcceptLabels compares what name's worker says it accepts with what
// was set here. A coordinator that knows of no list (a new one, or the
// machine left and joined again) takes over the worker's: forgetting it
// would open the machine.
func (c *Coordinator) settleAcceptLabels(cur model.Machine, said []string, checks bool) {
	switch {
	case !checks || cur.EphemeralJob != "":
	case !cur.AcceptLabelsSet:
		if len(said) > 0 {
			_ = c.store.SetAcceptLabels(cur.Name, said)
			fmt.Fprintf(os.Stderr, "takt: %s accepts %s, as its worker says\n", cur.Name, acceptWords(said))
		}
	case !slices.Equal(said, cur.AcceptLabels):
		go c.sendAcceptLabels(cur.Name)
	}
}

// mayKnow says whether the machine a request came from may learn about j:
// one that wouldn't take the job isn't told of it either, unless it
// submitted it or ran it.
func (c *Coordinator) mayKnow(from string, j model.Job) bool {
	if from == "" || j.Submitter == from || j.Machine == from {
		return true
	}
	m, ok, err := c.store.GetMachine(from)
	return err == nil && ok && m.RefusesLabels(j.Labels) == ""
}

// onlyKnown guards a route about one job: to a machine that may not know
// it, there is no such job.
func (c *Coordinator) onlyKnown(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if from := clientMachine(r); from != "" {
			if j, ok, err := c.store.GetJob(r.PathValue("id")); err != nil || ok && !c.mayKnow(from, j) {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
		}
		h(w, r)
	}
}

// hideUnknown drops from st what the machine from may not know.
func (c *Coordinator) hideUnknown(st *model.StatusSummary, from string) {
	if from == "" {
		return
	}
	hidden := func(j model.Job) bool { return !c.mayKnow(from, j) }
	st.Running = slices.DeleteFunc(st.Running, hidden)
	st.Queued = slices.DeleteFunc(st.Queued, hidden)
	st.Recent = slices.DeleteFunc(st.Recent, hidden)
	// An upload is no job yet: it says nothing of its labels.
	if m, ok, err := c.store.GetMachine(from); err != nil || !ok || len(m.AcceptLabels) > 0 {
		st.Uploads = slices.DeleteFunc(st.Uploads, func(u model.Upload) bool { return u.Submitter != from })
	}
}

// SetAcceptLabels sets which jobs a machine takes; none means every job.
func (c *Client) SetAcceptLabels(ctx context.Context, name string, labels []string) error {
	if labels == nil {
		labels = []string{}
	}
	return c.doJSON(ctx, "POST", "/machines/"+url.PathEscape(name)+"/settings", map[string][]string{"accept_labels": labels}, nil)
}

// notAdmitted puts j back in the queue: m's accept list changed after the
// job was placed there, and nothing of it ran.
func (c *Coordinator) notAdmitted(j model.Job, m model.Machine, logFile io.Writer, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cur, ok, _ := c.store.GetJob(j.ID)
	if !ok || cur.State != model.StateRunning || cur.Attempt() != j.Attempt() {
		return
	}
	_, _ = fmt.Fprintf(logFile, "takt: %v; back to the queue\n", err)
	backToQueue(&cur)
	_ = c.store.SaveJob(cur)
	c.triggerTick()
}
