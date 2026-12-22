package sandboxbash

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/brasalabs6/norma/permission"
	actool "github.com/brasalabs6/norma/tool"
)

// fakeKaliMCP emulates the REST surface of kali-mcp v0.2's sandbox
// orchestrator (POST /sandbox, DELETE /sandbox/{id}, POST /sandbox/{id}/exec,
// GET /sandbox/{id}/output/{job}) with the same response shapes the real
// server emits, so the tool's client is tested against the actual contract.
type fakeKaliMCP struct {
	mu sync.Mutex

	apiKey     string
	created    map[string]bool
	deleted    []string
	execCalls  []execCall
	nextStatus map[string]string // job_id -> status for the NEXT poll (then advances)
	jobStatus  map[string][]string
	jobOutput  map[string]string
	jobExit    map[string]int
	jobSeq     int
}

type execCall struct {
	TaskID   string
	Command  string
	TimeoutS int
	WaitS    int
}

func newFake(apiKey string) *fakeKaliMCP {
	return &fakeKaliMCP{
		apiKey:     apiKey,
		created:    map[string]bool{},
		nextStatus: map[string]string{},
		jobStatus:  map[string][]string{},
		jobOutput:  map[string]string{},
		jobExit:    map[string]int{},
	}
}

func (f *fakeKaliMCP) authOK(r *http.Request) bool {
	return r.Header.Get("X-API-Key") == f.apiKey
}

func (f *fakeKaliMCP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !f.authOK(r) {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": "unauthorized"})
		return
	}
	path := strings.Trim(strings.TrimPrefix(r.URL.Path, "/sandbox"), "/")
	switch {
	case path == "" && r.Method == http.MethodPost:
		var req struct {
			TaskID string `json:"task_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		f.created[req.TaskID] = true
		f.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"task_id": req.TaskID, "state": "running", "container": "kali-sbx-" + req.TaskID,
		})
	case len(strings.Split(path, "/")) == 1 && r.Method == http.MethodDelete:
		f.mu.Lock()
		delete(f.created, path)
		f.deleted = append(f.deleted, path)
		f.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"deleted": path})
	case strings.HasSuffix(path, "/exec") && r.Method == http.MethodPost:
		taskID := strings.TrimSuffix(path, "/exec")
		var req struct {
			Command  string `json:"command"`
			TimeoutS int    `json:"timeout_s"`
			WaitS    int    `json:"wait_s"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		f.jobSeq++
		jobID := fmt.Sprintf("job%d", f.jobSeq)
		f.execCalls = append(f.execCalls, execCall{TaskID: taskID, Command: req.Command, TimeoutS: req.TimeoutS, WaitS: req.WaitS})
		if _, seeded := f.jobStatus[jobID]; !seeded {
			f.jobStatus[jobID] = []string{"done"} // default: finished by first poll
			f.jobOutput[jobID] = "hello from sandbox"
			f.jobExit[jobID] = 0
		}
		f.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"job_id": jobID, "status": "running", "output": "", "exit_code": 0,
		})
	case strings.Contains(path, "/output/") && r.Method == http.MethodGet:
		parts := strings.Split(path, "/")
		jobID := parts[len(parts)-1]
		f.mu.Lock()
		statuses := f.jobStatus[jobID]
		status := "running"
		if len(statuses) > 0 {
			status = statuses[0]
			f.jobStatus[jobID] = statuses[1:]
		}
		out := f.jobOutput[jobID]
		code := f.jobExit[jobID]
		f.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"job_id": jobID, "status": status, "output": out, "exit_code": code,
		})
	default:
		http.NotFound(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func newTestTool(t *testing.T, fake *fakeKaliMCP, taskID int64) actool.CoreTool {
	t.Helper()
	// Fast polls: every test that reaches the poll loop would otherwise wait
	// the production 2s cadence.
	old := pollEvery
	pollEvery = 10 * time.Millisecond
	t.Cleanup(func() { pollEvery = old })
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	return New(Config{BaseURL: srv.URL, APIKey: fake.apiKey}, taskID)
}

func callBash(t *testing.T, tool actool.CoreTool, input string) (string, bool) {
	t.Helper()
	res, err := tool.Call(context.Background(), json.RawMessage(input), &actool.ToolContext{})
	if err != nil {
		t.Fatalf("tool call returned transport error: %v", err)
	}
	return res.Flatten(), res.IsError
}

// --- contract: identity ---

func TestToolIdentityMatchesBash(t *testing.T) {
	tool := newTestTool(t, newFake("k"), 42)
	if tool.Name() != "Bash" {
		t.Fatalf("Name() = %q, want Bash (drop-in replacement)", tool.Name())
	}
	schema := tool.InputSchema()
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("schema properties missing: %#v", schema)
	}
	for _, k := range []string{"command", "timeout_ms"} {
		if _, ok := props[k]; !ok {
			t.Errorf("schema missing %q (must match norma Bash)", k)
		}
	}
	if req, ok := schema["required"].([]any); !ok || len(req) != 1 || req[0] != "command" {
		t.Errorf("schema required = %#v, want [command]", schema["required"])
	}
	if tool.IsReadOnly(json.RawMessage(`{}`)) {
		t.Error("Bash replacement must not be read-only")
	}
}

// --- contract: exec → poll → output ---

func TestExecRunsCommandInSandboxAndReturnsOutput(t *testing.T) {
	fake := newFake("k")
	tool := newTestTool(t, fake, 7)
	out, isErr := callBash(t, tool, `{"command":"echo hello"}`)
	if isErr {
		t.Fatalf("unexpected error: %s", out)
	}
	if !strings.Contains(out, "hello from sandbox") {
		t.Fatalf("output = %q, want the sandbox job output", out)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.execCalls) != 1 {
		t.Fatalf("exec calls = %d, want 1", len(fake.execCalls))
	}
	call := fake.execCalls[0]
	if call.TaskID != "task-7" {
		t.Errorf("exec task_id = %q, want task-7 (from the closed-over task identity)", call.TaskID)
	}
	if call.Command != "echo hello" {
		t.Errorf("exec command = %q, want the model's command verbatim", call.Command)
	}
}

func TestExecFailedExitCodeIsError(t *testing.T) {
	fake := newFake("k")
	fake.jobExit["preset"] = 2 // set after job creation below
	tool := newTestTool(t, fake, 7)
	// Pre-seed the next job's exit code via the exec handler.
	fake.mu.Lock()
	fake.jobSeq = 0
	fake.jobStatus["job1"] = []string{"failed"}
	fake.jobExit["job1"] = 2
	fake.jobOutput["job1"] = "boom"
	fake.mu.Unlock()
	out, isErr := callBash(t, tool, `{"command":"false"}`)
	if !isErr {
		t.Fatalf("failed command must be an error result, got %q", out)
	}
	if !strings.Contains(out, "boom") || !strings.Contains(out, "2") {
		t.Fatalf("error output missing exit evidence: %q", out)
	}
}

func TestExecTimeoutStatusIsError(t *testing.T) {
	fake := newFake("k")
	fake.mu.Lock()
	fake.jobStatus["job1"] = []string{"timeout"}
	fake.jobExit["job1"] = -1
	fake.jobOutput["job1"] = "partial"
	fake.mu.Unlock()
	tool := newTestTool(t, fake, 7)
	out, isErr := callBash(t, tool, `{"command":"sleep 999"}`)
	if !isErr {
		t.Fatalf("timeout must surface as an error, got %q", out)
	}
	if !strings.Contains(out, "timed out") {
		t.Fatalf("error should say timed out: %q", out)
	}
	if !strings.Contains(out, "partial") {
		t.Fatalf("error should carry the partial output: %q", out)
	}
}

func TestExecPollsUntilTerminal(t *testing.T) {
	fake := newFake("k")
	fake.mu.Lock()
	// three running polls before the job lands
	fake.jobStatus["job1"] = []string{"running", "running", "running", "done"}
	fake.jobOutput["job1"] = "hello from sandbox"
	fake.mu.Unlock()
	tool := newTestTool(t, fake, 7)
	out, isErr := callBash(t, tool, `{"command":"slow-scan"}`)
	if isErr {
		t.Fatalf("unexpected error: %s", out)
	}
	if !strings.Contains(out, "hello from sandbox") {
		t.Fatalf("output = %q", out)
	}
}

// --- contract: run_in_background is rejected clearly (v1) ---

func TestBackgroundRejectedWithClearError(t *testing.T) {
	tool := newTestTool(t, newFake("k"), 7)
	out, isErr := callBash(t, tool, `{"command":"sleep 999","run_in_background":true}`)
	if !isErr {
		t.Fatalf("run_in_background must be rejected in v1, got %q", out)
	}
	if !strings.Contains(out, "background") {
		t.Fatalf("rejection must say why: %q", out)
	}
}

// --- contract: timeout_ms bounds the whole call ---

func TestTimeoutMSCapsPolling(t *testing.T) {
	fake := newFake("k")
	fake.mu.Lock()
	// job never finishes
	fake.jobStatus["job1"] = []string{"running"}
	fake.mu.Unlock()
	tool := newTestTool(t, fake, 7)
	start := time.Now()
	out, isErr := callBash(t, tool, `{"command":"slow","timeout_ms":300}`)
	if !isErr {
		t.Fatalf("never-finishing job must time out, got %q", out)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("timeout_ms not enforced: took %s", elapsed)
	}
}

// --- contract: transport failures are tool errors ---

func TestUnreachableServerIsToolError(t *testing.T) {
	tool := New(Config{BaseURL: "http://127.0.0.1:1", APIKey: "k"}, 7)
	out, isErr := callBash(t, tool, `{"command":"echo hi"}`)
	if !isErr {
		t.Fatalf("unreachable orchestrator must be a tool error, got %q", out)
	}
}

func TestUnauthorizedIsToolError(t *testing.T) {
	fake := newFake("right-key")
	srv := httptest.NewServer(fake)
	defer srv.Close()
	tool := New(Config{BaseURL: srv.URL, APIKey: "wrong-key"}, 7)
	out, isErr := callBash(t, tool, `{"command":"echo hi"}`)
	if !isErr {
		t.Fatalf("bad API key must be a tool error, got %q", out)
	}
}

// --- contract: lifecycle ---

func TestEnsureCreatesSandboxIdempotently(t *testing.T) {
	fake := newFake("k")
	srv := httptest.NewServer(fake)
	defer srv.Close()
	c := NewClient(Config{BaseURL: srv.URL, APIKey: fake.apiKey})
	if err := c.Ensure(context.Background(), "task-9"); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if err := c.Ensure(context.Background(), "task-9"); err != nil {
		t.Fatalf("second Ensure must be idempotent: %v", err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if !fake.created["task-9"] {
		t.Fatal("sandbox was never created")
	}
}

func TestReleaseDeletesSandbox(t *testing.T) {
	fake := newFake("k")
	srv := httptest.NewServer(fake)
	defer srv.Close()
	c := NewClient(Config{BaseURL: srv.URL, APIKey: fake.apiKey})
	_ = c.Ensure(context.Background(), "task-9")
	if err := c.Release(context.Background(), "task-9"); err != nil {
		t.Fatalf("Release: %v", err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.deleted) != 1 || fake.deleted[0] != "task-9" {
		t.Fatalf("deleted = %v, want [task-9]", fake.deleted)
	}
}

// TestTaskIDContract: veryforge is the producer of the task-<N> identity. Ensure
// sends it verbatim in the POST body and Release/Exec use it in the path, so
// the orchestrator (which normalizes proxyUser) receives exactly "task-42" —
// never "task-task-42" from this side.
func TestTaskIDContract(t *testing.T) {
	var gotBody string
	var gotPaths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPaths = append(gotPaths, r.Method+" "+r.URL.Path)
		if r.Method == http.MethodPost && r.URL.Path == "/sandbox" {
			var req struct {
				TaskID string `json:"task_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			gotBody = req.TaskID
		}
		writeJSON(w, http.StatusOK, map[string]any{"job_id": "j1", "status": "done", "exit_code": 0})
	}))
	defer srv.Close()

	c := NewClient(Config{BaseURL: srv.URL, APIKey: "k"})
	if err := c.Ensure(context.Background(), "task-42"); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if gotBody != "task-42" {
		t.Fatalf("POST /sandbox task_id = %q, want task-42", gotBody)
	}
	if err := c.Release(context.Background(), "task-42"); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if _, err := c.Exec(context.Background(), "task-42", "id", 5); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	want := []string{"POST /sandbox", "DELETE /sandbox/task-42", "POST /sandbox/task-42/exec"}
	if strings.Join(gotPaths, ",") != strings.Join(want, ",") {
		t.Fatalf("paths = %v, want %v", gotPaths, want)
	}
}

// TestClientTimeoutDefaultsTo120s: the HTTP client must outlast a Cloudflare
// microVM cold start (the old 30s cut Ensure off mid-boot). Zero Timeout
// resolves to 120s; an explicit override is honored.
func TestClientTimeoutDefaultsTo120s(t *testing.T) {
	if got := NewClient(Config{BaseURL: "http://x", APIKey: "k"}).http.Timeout; got < 120*time.Second {
		t.Fatalf("default client timeout = %s, want >= 120s", got)
	}
	if got := NewClient(Config{BaseURL: "http://x", APIKey: "k", Timeout: 45 * time.Second}).http.Timeout; got != 45*time.Second {
		t.Fatalf("override client timeout = %s, want 45s", got)
	}
}

// TestEnsureHonorsSlowColdStart: Ensure must survive a create slower than the
// old 30s client timeout when Config.Timeout allows it. The fake delays 150ms
// and the test uses a 2s client timeout; a 50ms timeout must fail.
func TestEnsureHonorsSlowColdStart(t *testing.T) {
	slow := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(150 * time.Millisecond)
		writeJSON(w, http.StatusOK, map[string]any{"task_id": "task-9", "state": "running"})
	})
	srv := httptest.NewServer(slow)
	defer srv.Close()

	if err := NewClient(Config{BaseURL: srv.URL, APIKey: "k", Timeout: 2 * time.Second}).Ensure(context.Background(), "task-9"); err != nil {
		t.Fatalf("Ensure with 2s timeout must succeed against a 150ms cold start: %v", err)
	}
	if err := NewClient(Config{BaseURL: srv.URL, APIKey: "k", Timeout: 50 * time.Millisecond}).Ensure(context.Background(), "task-9"); err == nil {
		t.Fatal("Ensure with 50ms timeout must fail against a 150ms cold start")
	}
}

// --- contract: safety floor parity ---

func TestCatastrophicCommandsDenied(t *testing.T) {
	tool := newTestTool(t, newFake("k"), 7)
	for _, cmd := range []string{
		"rm -rf /",
		":(){ :|:& };:",
		"mkfs.ext4 /dev/sda1",
		"dd if=/dev/zero of=/dev/sda",
	} {
		dec := tool.CheckPermissions(context.Background(), json.RawMessage(fmt.Sprintf(`{"command":%q}`, cmd)), permission.Context{})
		if dec.Behavior != permission.Deny {
			t.Errorf("catastrophic command %q was not denied", cmd)
		}
	}
	// ordinary commands still ask
	dec := tool.CheckPermissions(context.Background(), json.RawMessage(`{"command":"ls"}`), permission.Context{})
	if dec.Behavior == permission.Deny {
		t.Error("ordinary command must not be hard-denied")
	}
}

// --- contract: empty command ---

func TestEmptyCommandRejected(t *testing.T) {
	tool := newTestTool(t, newFake("k"), 7)
	out, isErr := callBash(t, tool, `{"command":"  "}`)
	if !isErr {
		t.Fatalf("empty command rejected, got %q", out)
	}
}

// --- contract: sandbox missing at exec time ---

func TestExecWithoutSandboxIsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/exec") {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "sandbox not found"})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	tool := New(Config{BaseURL: srv.URL, APIKey: "k"}, 7)
	out, isErr := callBash(t, tool, `{"command":"echo hi"}`)
	if !isErr {
		t.Fatalf("missing sandbox must be an error, got %q", out)
	}
}
