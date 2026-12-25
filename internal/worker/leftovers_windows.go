package worker

// stopLeft has nothing to do: closing or ending the job's Job Object ends
// every process in it, and none can leave it (no breakaway is allowed).
func stopLeft(string) (wait func()) { return func() {} }
