// Package sandboxbash is the worker's Bash replacement for sandboxed tasks
// (kali-integration K2): same tool name, schema and prompt as norma's Bash,
// but the command executes inside the task's dedicated Kali sandbox via the
// kali-mcp sandbox orchestrator REST API, and the tool result carries the
// sandbox job's combined output. The VeryForge filesystem stays invisible to the
// command — file work goes through the host-side Read/Write/Edit tools.
//
// Lifecycle (Ensure/Release) lives on Client so the worker can bracket a whole
// run: create the sandbox at run start (idempotent), destroy it at run end.
// The tool itself only talks to exec/output, so a sandbox that vanished
// mid-run surfaces as a plain tool error the model can react to.
package sandboxbash

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/brasalabs6/norma/permission"
	actool "github.com/brasalabs6/norma/tool"
)

// Config is the orchestrator connection, resolved once at server boot from
// VERYFORGE_KALI_MCP_URL / VERYFORGE_KALI_MCP_KEY and threaded into the worker.
type Config struct {
	BaseURL string        // kali-mcp base URL, e.g. http://kali-mcp:8789
	APIKey  string        // X-API-Key value
	Timeout time.Duration // per-request HTTP timeout; zero = 120s (Cloudflare cold start)
}

// defaultClientTimeout outlasts a Cloudflare Containers microVM cold start
// (image pull + boot + egress probes), which can exceed 30s.
const defaultClientTimeout = 120 * time.Second

// Client talks to the kali-mcp sandbox orchestrator.
type Client struct {
	cfg  Config
	http *http.Client
}

// NewClient builds the orchestrator client.
func NewClient(cfg Config) *Client {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultClientTimeout
	}
	return &Client{cfg: cfg, http: &http.Client{Timeout: timeout}}
}

// sandboxID renders the per-task sandbox identity.
func sandboxID(taskID int64) string { return "task-" + strconv.FormatInt(taskID, 10) }

// Ensure creates the task's sandbox (idempotent on the server side).
func (c *Client) Ensure(ctx context.Context, taskID string) error {
	body, err := c.post(ctx, "/sandbox", map[string]any{"task_id": taskID})
	if err != nil {
		return err
	}
	_ = body
	return nil
}

// Release destroys the task's sandbox (best-effort).
func (c *Client) Release(ctx context.Context, taskID string) error {
	_, err := c.request(ctx, http.MethodDelete, "/sandbox/"+taskID, nil)
	return err
}

// execResponse is the job snapshot the exec endpoint returns.
type execResponse struct {
	JobID    string `json:"job_id"`
	Status   string `json:"status"`
	Output   string `json:"output"`
	ExitCode int    `json:"exit_code"`
}

// outputResponse is the job snapshot the output endpoint returns.
type outputResponse struct {
	JobID    string `json:"job_id"`
	Status   string `json:"status"`
	Output   string `json:"output"`
	ExitCode int    `json:"exit_code"`
}

// Exec starts a job in the sandbox and returns its snapshot.
func (c *Client) Exec(ctx context.Context, taskID, command string, timeoutS int) (*execResponse, error) {
	var out execResponse
	if err := c.postJSON(ctx, "/sandbox/"+taskID+"/exec",
		map[string]any{"command": command, "timeout_s": timeoutS, "wait_s": 5}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Output polls one job's snapshot.
func (c *Client) Output(ctx context.Context, taskID, jobID string) (*outputResponse, error) {
	var out outputResponse
	path := "/sandbox/" + taskID + "/output/" + jobID
	if err := c.getJSON(ctx, path, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) post(ctx context.Context, path string, body any) (map[string]any, error) {
	var out map[string]any
	if err := c.postJSON(ctx, path, body, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) postJSON(ctx context.Context, path string, body any, out any) error {
	return c.requestJSON(ctx, http.MethodPost, path, body, out)
}

func (c *Client) getJSON(ctx context.Context, path string, out any) error {
	return c.requestJSON(ctx, http.MethodGet, path, nil, out)
}

func (c *Client) request(ctx context.Context, method, path string, body any) (map[string]any, error) {
	var out map[string]any
	if err := c.requestJSON(ctx, method, path, body, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) requestJSON(ctx context.Context, method, path string, body any, out any) error {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(c.cfg.BaseURL, "/")+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("X-API-Key", c.cfg.APIKey)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		msg := strings.TrimSpace(string(raw))
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &e) == nil && e.Error != "" {
			msg = e.Error
		}
		return fmt.Errorf("kali-mcp %s %s: %s: %s", method, path, http.StatusText(resp.StatusCode), msg)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// catastrophic matches norma's private safety floor (tool/bash.go): the same
// irreversibly destructive patterns must be blocked before the command ever
// leaves for the sandbox.
var catastrophic = []*regexp.Regexp{
	regexp.MustCompile(`\brm\s+(-[a-zA-Z]*\s+)*-[a-zA-Z]*[rf][a-zA-Z]*\s+(-[a-zA-Z]+\s+)*/(\s|$)`), // rm -rf /
	regexp.MustCompile(`:\s*\(\s*\)\s*\{\s*:\s*\|\s*:\s*&\s*\}\s*;`),                               // fork bomb
	regexp.MustCompile(`\bmkfs\.\w+\s+/dev/`),                                                      // format a device
	regexp.MustCompile(`\bdd\b[^\n]*\bof=/dev/(sd|nvme|hd)`),                                       // overwrite a disk
}

// poll cadence for the foreground exec loop.
const (
	defaultTimeout = 120 * time.Second
	maxTimeout     = 600 * time.Second
)

// pollEvery is the poll interval for the foreground exec loop. A package var
// so tests can shorten it; production uses the default.
var pollEvery = 2 * time.Second

// New builds the worker's Bash replacement bound to one task's sandbox.
// taskID is closed over — never accepted from model input.
func New(cfg Config, taskID int64) actool.CoreTool {
	c := NewClient(cfg)
	id := sandboxID(taskID)
	props := map[string]any{
		"command":    map[string]any{"type": "string", "description": "The shell command to execute."},
		"timeout_ms": map[string]any{"type": "integer", "description": "Timeout in ms (default 120000, max 600000)."},
	}
	desc := "Executes a shell command inside this task's isolated Kali sandbox and returns combined stdout and stderr. The sandbox has the full Kali toolset; its egress is routed through the chainbox. The VeryForge filesystem is NOT visible from the sandbox — use the file tools (Read/Write/Edit) for file work, and Bash only to run commands."
	prompt := "The command runs through the sandbox's shell, so you are not limited to one command: chain steps with && or ;, use pipes, and pass multi-line scripts or heredocs. For anything beyond a simple one-liner — loops, parsing, string/JSON handling, HTTP logic, computation — prefer writing a short script (Python, shell, etc.) and executing it (e.g. via a heredoc) rather than forcing everything into a single command. A timeout (default 120s, max 600s) applies. Avoid commands needing interactive input."
	return actool.Build(actool.Spec{
		Name:        "Bash",
		Description: desc,
		Prompt:      prompt,
		Schema: map[string]any{
			"type":       "object",
			"properties": props,
			"required":   []any{"command"},
		},
		Permissions: func(_ context.Context, input json.RawMessage, _ permission.Context) permission.Decision {
			var in struct {
				Command string `json:"command"`
			}
			_ = json.Unmarshal(input, &in)
			for _, re := range catastrophic {
				if re.MatchString(in.Command) {
					return permission.Denied("denied: command appears irreversibly destructive and is blocked by the safety floor")
				}
			}
			return permission.AskUser("run shell command: " + in.Command)
		},
		Run: func(ctx context.Context, input json.RawMessage, tc *actool.ToolContext) (actool.Result, error) {
			var in struct {
				Command         string `json:"command"`
				TimeoutMS       int    `json:"timeout_ms"`
				RunInBackground bool   `json:"run_in_background"`
			}
			if err := json.Unmarshal(input, &in); err != nil {
				return actool.Result{}, err
			}
			if strings.TrimSpace(in.Command) == "" {
				return actool.Errorf("Error: command is required"), nil
			}
			if in.RunInBackground {
				return actool.Errorf("Error: run_in_background is not supported in sandbox mode; run the command in the foreground with a timeout instead"), nil
			}
			timeout := defaultTimeout
			if in.TimeoutMS > 0 {
				timeout = time.Duration(in.TimeoutMS) * time.Millisecond
				if timeout > maxTimeout {
					timeout = maxTimeout
				}
			}
			return runForeground(ctx, c, id, in.Command, timeout, tc), nil
		},
	})
}

// timeoutSeconds converts the tool timeout to the orchestrator's whole-second
// budget, flooring at 1s so a sub-second tool timeout still gives the job a
// slot (the poll loop enforces the real deadline client-side anyway).
func timeoutSeconds(d time.Duration) int {
	s := int(d / time.Second)
	if s < 1 {
		s = 1
	}
	return s
}

// runForeground starts the job and polls until it is terminal or the caller's
// timeout fires. Output is captured through actool.Capture so oversized output
// spills to the run dir exactly like norma's Bash.
func runForeground(ctx context.Context, c *Client, id, command string, timeout time.Duration, tc *actool.ToolContext) actool.Result {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	exec, err := c.Exec(ctx, id, command, timeoutSeconds(timeout))
	if err != nil {
		return actool.Errorf("Error: sandbox exec failed: " + err.Error())
	}
	if exec.Status != "running" {
		return jobResult(tc, exec.Status, exec.Output, exec.ExitCode)
	}
	// Poll until terminal, the run ctx fires, or the tool budget is gone.
	tick := time.NewTicker(pollEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return actool.Errorf(fmt.Sprintf("command timed out after %s (job %s still running in the sandbox)", timeout, exec.JobID))
		case <-tick.C:
			out, err := c.Output(ctx, id, exec.JobID)
			if err != nil {
				if ctx.Err() != nil {
					return actool.Errorf(fmt.Sprintf("command timed out after %s (job %s still running in the sandbox)", timeout, exec.JobID))
				}
				return actool.Errorf("Error: sandbox poll failed: " + err.Error())
			}
			switch out.Status {
			case "running":
				continue
			case "done":
				return jobResult(tc, "done", out.Output, out.ExitCode)
			case "timeout":
				return actool.Errorf(actool.Capture(tc, out.Output) + fmt.Sprintf("\n\n[command timed out after %s]", timeout))
			case "killed", "failed":
				return jobResult(tc, out.Status, out.Output, out.ExitCode)
			default:
				continue
			}
		}
	}
}

// jobResult renders a terminal job snapshot the way norma's Bash renders a
// finished process: success returns the captured output, failure appends the
// exit code.
func jobResult(tc *actool.ToolContext, status, output string, exitCode int) actool.Result {
	if status == "done" {
		if strings.TrimSpace(output) == "" {
			output = "(command produced no output)"
		}
		return actool.Text(actool.Capture(tc, output))
	}
	if strings.TrimSpace(output) == "" {
		output = "(no output)"
	}
	return actool.Errorf(fmt.Sprintf("%s\n\n[exit code %d]", actool.Capture(tc, output), exitCode))
}
