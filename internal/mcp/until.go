package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"takt.now/takt/internal/coord"
)

// logsUntil is the logs tool given until: the first line of the job's log
// that matches, or that the job ended first, or still running when the
// timeout (under the MCP client's own) passes.
func logsUntil(ctx context.Context, client *coord.Client, req *mcp.CallToolRequest, in LogsInput) (*mcp.CallToolResult, any, error) {
	if in.JobID == "" {
		return nil, nil, errors.New("give job_id: the id run returned")
	}
	re, err := regexp.Compile(in.Until)
	if err != nil {
		return nil, nil, fmt.Errorf("until %q isn't a regular expression: %v", in.Until, err)
	}
	timeout := waitDefault
	if in.TimeoutSeconds > 0 {
		timeout = min(time.Duration(in.TimeoutSeconds)*time.Second, waitMax)
	}
	start := time.Now()
	wctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	stop := sendProgress(wctx, client, req, in.JobID, start)
	res, err := client.LogsUntil(wctx, in.JobID, re, nil, nil)
	stop()
	out := map[string]any{"job_id": in.JobID}
	switch {
	case res.Matched:
		out["matched"] = true
		out["line"] = res.Line
	case err != nil && ctx.Err() == nil && errors.Is(wctx.Err(), context.DeadlineExceeded):
		out["matched"] = false
		out["state"] = "running"
		if j, ok := currentJob(ctx, client, in.JobID); ok {
			putProgress(out, j)
		}
		out["next"] = fmt.Sprintf("no line matched after %s: call logs with until again, or wait for the job's end", time.Since(start).Round(time.Second))
	case err != nil:
		return nil, nil, err
	default:
		out["matched"] = false
		j, err := client.Wait(ctx, in.JobID) // it's over: this answers at once
		if err != nil {
			return nil, nil, err
		}
		out["state"] = j.State
		out["exit_code"] = j.ExitCode
		if j.Reason != "" {
			out["reason"] = j.Reason
		}
		out["next"] = "the job ended before a line matched: read log_tail for why"
	}
	if !res.Matched {
		if logs, err := client.Logs(ctx, in.JobID); err == nil && logs != "" {
			out["log_tail"] = jobTail(logs, 20, 20)
		}
	}
	return jsonResult(out), nil, nil
}
