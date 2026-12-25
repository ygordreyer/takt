package worker

// bootID: Windows has no id of its own for a boot, so a restart proves
// nothing here by itself. It needn't: the runner ends with it.
func bootID() string { return "" }

// watchTree has nothing to record: the runner holds the one handle to the
// job's Job Object, which ends every process in it when the runner ends
// (JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE).
func watchTree(string) (stop func()) { return func() {} }

func processesLeft(dir, _ string, _ int) string {
	if takt(readPIDFile(dir)) {
		return "its runner"
	}
	return ""
}

func killLeft(string, string, int) {}

// containersLeft: a job with a container isn't placed on Windows with a
// seat (sched.refuseSeats).
func containersLeft(string, string, int) string { return "" }
