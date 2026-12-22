package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/brasalabs6/veriforge-x/db"
	"github.com/brasalabs6/norma/llm"
	actool "github.com/brasalabs6/norma/tool"
)

// sandboxFakeMCP emulates the kali-mcp sandbox REST surface for worker-level
// tests: records lifecycle calls and serves exec jobs.
type sandboxFakeMCP struct {
	mu       sync.Mutex
	apiKey   string
	created  []string
	deleted  []string
	execCmds []string
	// failCreate makes POST /sandbox return 500 (simulating an unavailable
	// orchestrator).
	failCreate bool
	// createDelay simulates a slow cold start (Cloudflare microVM boot).
	createDelay time.Duration
	// execOutput is what a finished job reports.
	execOutput string
}

func (f *sandboxFakeMCP) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /sandbox", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != f.apiKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req struct {
			TaskID string `json:"task_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		delay := f.createDelay
		f.mu.Unlock()
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.failCreate {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "docker unavailable"})
			return
		}
		f.created = append(f.created, req.TaskID)
		_ = json.NewEncoder(w).Encode(map[string]any{"task_id": req.TaskID, "state": "running"})
	})
	mux.HandleFunc("DELETE /sandbox/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.deleted = append(f.deleted, r.PathValue("id"))
		_ = json.NewEncoder(w).Encode(map[string]any{"deleted": r.PathValue("id")})
	})
	mux.HandleFunc("POST /sandbox/{id}/exec", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Command string `json:"command"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.execCmds = append(f.execCmds, req.Command)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"job_id": "j1", "status": "done", "output": f.execOutput, "exit_code": 0,
		})
	})
	mux.HandleFunc("GET /sandbox/{id}/output/{job}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"job_id": "j1", "status": "done", "output": f.execOutput, "exit_code": 0,
		})
	})
	return mux
}

// bashToolProvider answers the first model turn with one Bash tool_use, then
// finishes with a text summary.
type bashToolProvider struct {
	mu      sync.Mutex
	turn    int
	command string
	results []string
	sawBash bool
	toolNames []string
}

func (p *bashToolProvider) Complete(_ context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.turn++
	if p.turn == 1 {
		for _, t := range req.Tools {
			p.toolNames = append(p.toolNames, t.Name)
			if t.Name == "Bash" {
				p.sawBash = true
			}
		}
		return llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{{
				Type: llm.BlockToolUse, ID: "toolu_1", Name: "Bash",
				Input: json.RawMessage(fmt.Sprintf(`{"command":%q}`, p.command)),
			}},
		}, "tool_use", llm.Usage{}, nil
	}
	// Later turns: record every tool_result block the conversation carries so
	// the tests can assert what the Bash tool actually returned.
	for _, m := range req.Messages {
		if m.Role != llm.RoleUser {
			continue
		}
		for _, b := range m.Content {
			if b.Type == llm.BlockToolResult {
				for _, c := range b.Content {
					if c.Type == llm.BlockText {
						p.results = append(p.results, c.Text)
					}
				}
			}
		}
	}
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("done")}}, "end_turn", llm.Usage{}, nil
}

func (p *bashToolProvider) Stream(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		yield(llm.StreamEvent{}, errors.New("test expects non-streaming"))
	}
}

// runSandboxWorker drives one full worker Execute against a fake intent, with
// the given sandbox config, and returns the fake MCP server + provider state.
func runSandboxWorker(t *testing.T, cfg SandboxConfig, command string) (*sandboxFakeMCP, *bashToolProvider, error) {
	t.Helper()
	fake := &sandboxFakeMCP{apiKey: "test-key", execOutput: "sentinel-sandbox-output"}
	srv := httptest.NewServer(fake.handler())
	t.Cleanup(srv.Close)
	if cfg.BaseURL == "use-fake" {
		cfg.BaseURL = srv.URL
	}
	prov := &bashToolProvider{command: command}
	w := NewWorker(prov, "test", t.TempDir(), nil, 10000, 3)
	w.SetNonStreaming(func() bool { return true })
	w.SetSandbox(cfg)

	d := testDB(t)
	t.Cleanup(func() { _ = d.Close() })
	expID, err := d.CreateExploration("sandbox test", "goal")
	if err != nil {
		t.Fatal(err)
	}
	ts := d.Exploration(expID)
	iid, err := ts.AddNode(db.KindIntent, map[string]any{"summary": "run a command"}, 1, "open", "human", nil)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := ts.GetNode(iid)
	if err != nil {
		t.Fatal(err)
	}
	_, _, runErr := w.Execute(context.Background(), "w1", 42, nil, ts, intent, nil, nil, nil, nil)
	return fake, prov, runErr
}

// TestWorkerSandboxLifecycle: with sandbox mode on, the run brackets with
// sandbox create/delete and the Bash tool routes through the orchestrator.
func TestWorkerSandboxLifecycle(t *testing.T) {
	fake, prov, runErr := runSandboxWorker(t, SandboxConfig{
		Mode: "kali", BaseURL: "use-fake", APIKey: "test-key", Fallback: true,
	}, "nmap -sV target")
	if runErr != nil {
		t.Fatalf("worker run: %v", runErr)
	}
	if !prov.sawBash {
		t.Fatal("model did not see a Bash tool")
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.created) != 1 || fake.created[0] != "task-42" {
		t.Fatalf("created = %v, want [task-42]", fake.created)
	}
	if len(fake.deleted) != 1 || fake.deleted[0] != "task-42" {
		t.Fatalf("deleted = %v, want [task-42] (sandbox must be released at run end)", fake.deleted)
	}
	if len(fake.execCmds) != 1 || fake.execCmds[0] != "nmap -sV target" {
		t.Fatalf("exec commands = %v", fake.execCmds)
	}
}

// TestWorkerSandboxFallback: orchestrator down + fallback on → the worker
// still runs, the model's Bash executes NATIVELY (real echo), and the run
// completes.
func TestWorkerSandboxFallback(t *testing.T) {
	prov := &bashToolProvider{command: "echo native-fallback-ran"}
	w := NewWorker(prov, "test", t.TempDir(), nil, 10000, 3)
	w.SetNonStreaming(func() bool { return true })
	// Point at a closed port: the orchestrator is unreachable.
	w.SetSandbox(SandboxConfig{Mode: "kali", BaseURL: "http://127.0.0.1:1", APIKey: "k", Fallback: true})

	d := testDB(t)
	t.Cleanup(func() { _ = d.Close() })
	expID, err := d.CreateExploration("fallback test", "goal")
	if err != nil {
		t.Fatal(err)
	}
	ts := d.Exploration(expID)
	iid, err := ts.AddNode(db.KindIntent, map[string]any{"summary": "run a command"}, 1, "open", "human", nil)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := ts.GetNode(iid)
	if err != nil {
		t.Fatal(err)
	}
	_, _, runErr := w.Execute(context.Background(), "w1", 42, nil, ts, intent, nil, nil, nil, nil)
	if runErr != nil {
		t.Fatalf("fallback run must not fail the task: %v", runErr)
	}
	if !strings.Contains(strings.Join(prov.results, "\n"), "native-fallback-ran") {
		t.Fatalf("native Bash did not run in fallback: results=%v", prov.results)
	}
}

// TestWorkerSandboxFallbackDisabled: fallback off + orchestrator down → the
// run fails with an explicit error.
func TestWorkerSandboxFallbackDisabled(t *testing.T) {
	_, _, runErr := runSandboxWorker(t, SandboxConfig{
		Mode: "kali", BaseURL: "http://127.0.0.1:1", APIKey: "k", Fallback: false,
	}, "echo hi")
	if runErr == nil {
		t.Fatal("fallback=0 with the orchestrator down must fail the run")
	}
	if !strings.Contains(runErr.Error(), "sandbox") {
		t.Fatalf("error should mention the sandbox: %v", runErr)
	}
}

// TestWorkerSandboxOffByDefault: no SetSandbox → native Bash, no orchestrator
// traffic (zero regression for the default path).
func TestWorkerSandboxOffByDefault(t *testing.T) {
	fake := &sandboxFakeMCP{apiKey: "test-key"}
	srv := httptest.NewServer(fake.handler())
	t.Cleanup(srv.Close)
	// Even with an orchestrator URL in reach, mode off must not touch it.
	prov := &bashToolProvider{command: "echo off-by-default"}
	w := NewWorker(prov, "test", t.TempDir(), nil, 10000, 3)
	w.SetNonStreaming(func() bool { return true })
	w.SetSandbox(SandboxConfig{Mode: "off", BaseURL: srv.URL, APIKey: "test-key"})

	d := testDB(t)
	t.Cleanup(func() { _ = d.Close() })
	expID, err := d.CreateExploration("off test", "goal")
	if err != nil {
		t.Fatal(err)
	}
	ts := d.Exploration(expID)
	iid, err := ts.AddNode(db.KindIntent, map[string]any{"summary": "run a command"}, 1, "open", "human", nil)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := ts.GetNode(iid)
	if err != nil {
		t.Fatal(err)
	}
	_, _, runErr := w.Execute(context.Background(), "w1", 42, nil, ts, intent, nil, nil, nil, nil)
	if runErr != nil {
		t.Fatalf("mode=off run: %v", runErr)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.created)+len(fake.deleted)+len(fake.execCmds) != 0 {
		t.Fatalf("mode=off must not talk to the orchestrator: created=%v deleted=%v exec=%v", fake.created, fake.deleted, fake.execCmds)
	}
	if !strings.Contains(strings.Join(prov.results, "\n"), "off-by-default") {
		t.Fatalf("native Bash did not run with mode=off: results=%v", prov.results)
	}
}

// TestSandboxLeaseRefcount: N concurrent runs of one task → exactly one
// create, and the delete fires only after the LAST run releases. This is the
// invariant that keeps concurrent worker loops of one task from tearing the
// sandbox out from under each other.
func TestSandboxLeaseRefcount(t *testing.T) {
	fake := &sandboxFakeMCP{apiKey: "k"}
	var mu sync.Mutex
	creates := 0
	counting := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/sandbox" {
			mu.Lock()
			creates++
			mu.Unlock()
		}
		fake.handler().ServeHTTP(w, r)
	})
	srv := httptest.NewServer(counting)
	t.Cleanup(srv.Close)

	const workers = 5
	ctx := context.Background()
	var wg sync.WaitGroup
	releases := make([]func(), workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			w := &Worker{}
			w.SetSandbox(SandboxConfig{Mode: "kali", BaseURL: srv.URL, APIKey: "k"})
			_, rel, err := w.beginSandbox(ctx, 42)
			if err != nil {
				t.Errorf("beginSandbox %d: %v", i, err)
				return
			}
			releases[i] = rel
		}(i)
	}
	wg.Wait()
	mu.Lock()
	if creates != 1 {
		mu.Unlock()
		t.Fatalf("creates = %d, want 1 for %d concurrent runs", creates, workers)
	}
	mu.Unlock()

	// Release all but one: the sandbox must survive.
	for i := 0; i < workers-1; i++ {
		if releases[i] != nil {
			releases[i]()
		}
	}
	fake.mu.Lock()
	if len(fake.deleted) != 0 {
		fake.mu.Unlock()
		t.Fatalf("sandbox destroyed while a run still holds it: %v", fake.deleted)
	}
	fake.mu.Unlock()

	// Last release destroys it.
	releases[workers-1]()
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.deleted) != 1 || fake.deleted[0] != "task-42" {
		t.Fatalf("final release must destroy the sandbox once, got %v", fake.deleted)
	}
}

// TestSandboxCreateHonorsCreateTimeout: the Ensure call must use the configured
// CreateTimeout instead of the old hardcoded 30s — a Cloudflare microVM cold
// start takes longer than 30s. A 200ms orchestrator delay fails a 50ms budget
// and succeeds with a 2s budget.
func TestSandboxCreateHonorsCreateTimeout(t *testing.T) {
	// Each attempt gets its own CreateTimeout; the retry backoff is 2s, so a
	// 50ms budget fails twice and the whole call stays well under 5s.
	t.Run("short budget fails", func(t *testing.T) {
		fake := &sandboxFakeMCP{apiKey: "k", createDelay: 200 * time.Millisecond}
		srv := httptest.NewServer(fake.handler())
		t.Cleanup(srv.Close)
		w := &Worker{}
		w.SetSandbox(SandboxConfig{Mode: "kali", BaseURL: srv.URL, APIKey: "k", Fallback: false, CreateTimeout: 50 * time.Millisecond})
		start := time.Now()
		_, _, err := w.beginSandbox(context.Background(), 77)
		if err == nil {
			t.Fatal("create slower than CreateTimeout must fail")
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Fatalf("short CreateTimeout was not enforced: took %s", elapsed)
		}
	})

	t.Run("long budget succeeds", func(t *testing.T) {
		fake := &sandboxFakeMCP{apiKey: "k", createDelay: 200 * time.Millisecond}
		srv := httptest.NewServer(fake.handler())
		t.Cleanup(srv.Close)
		w := &Worker{}
		w.SetSandbox(SandboxConfig{Mode: "kali", BaseURL: srv.URL, APIKey: "k", Fallback: false, CreateTimeout: 2 * time.Second})
		_, rel, err := w.beginSandbox(context.Background(), 78)
		if err != nil {
			t.Fatalf("create within CreateTimeout must succeed: %v", err)
		}
		if rel != nil {
			rel()
		}
	})

	// Zero CreateTimeout falls back to the 120s default, not the old 30s.
	t.Run("zero defaults to 120s", func(t *testing.T) {
		fake := &sandboxFakeMCP{apiKey: "k", createDelay: 200 * time.Millisecond}
		srv := httptest.NewServer(fake.handler())
		t.Cleanup(srv.Close)
		w := &Worker{}
		w.SetSandbox(SandboxConfig{Mode: "kali", BaseURL: srv.URL, APIKey: "k", Fallback: false})
		_, rel, err := w.beginSandbox(context.Background(), 79)
		if err != nil {
			t.Fatalf("zero CreateTimeout must default to 120s and succeed: %v", err)
		}
		if rel != nil {
			rel()
		}
	})
}

// TestSandboxDegradedSiblingFallsBack: when the first run's create fails with
// fallback on, a sibling run in the same lease window must ALSO fall back
// (the sandbox does not exist — exec would 404), and with fallback off the
// sibling must fail closed like the first.
func TestSandboxDegradedSiblingFallsBack(t *testing.T) {
	fake := &sandboxFakeMCP{apiKey: "k"}
	srv := httptest.NewServer(fake.handler())
	t.Cleanup(srv.Close)

	// First run: create fails (orchestrator says 500).
	fake.mu.Lock()
	fake.failCreate = true
	fake.mu.Unlock()
	w1 := &Worker{}
	w1.SetSandbox(SandboxConfig{Mode: "kali", BaseURL: srv.URL, APIKey: "k", Fallback: true})
	bash1, rel1, err1 := w1.beginSandbox(context.Background(), 42)
	if err1 != nil || bash1 != nil {
		t.Fatalf("first run: want fallback (nil tool, nil error), got tool=%v err=%v", bash1, err1)
	}
	rel1()

	// Sibling run in the same window: the lease is held by the degraded
	// marker only after a failed create; simulate the sibling arriving while
	// the marker is set (acquire again without a successful create).
	w2 := &Worker{}
	w2.SetSandbox(SandboxConfig{Mode: "kali", BaseURL: srv.URL, APIKey: "k", Fallback: true})
	bash2, rel2, err2 := w2.beginSandbox(context.Background(), 42)
	if err2 != nil || bash2 != nil {
		t.Fatalf("sibling run: want fallback too, got tool=%v err=%v", bash2, err2)
	}
	rel2()

	// With fallback off, the degraded sibling must fail closed.
	w3 := &Worker{}
	w3.SetSandbox(SandboxConfig{Mode: "kali", BaseURL: srv.URL, APIKey: "k", Fallback: false})
	_, _, err3 := w3.beginSandbox(context.Background(), 42)
	if err3 == nil {
		t.Fatal("sibling with fallback off must fail closed")
	}
}

// TestWorkerSandboxDropsNativeShellTools: in sandbox mode the worker must not
// receive the interactive-shell tools (shell_open/shell_send/...) nor the
// background-task tools (Monitor/TaskOutput/...), because both spawn native
// bash on the VeryForge host via exec.Command/Manager.Spawn, outside the Kali
// sandbox — a host-execution bypass when VERYFORGE_SANDBOX_FALLBACK=0.
func TestWorkerSandboxDropsNativeShellTools(t *testing.T) {
	// Simulate the production wiring: ToolResolve re-injects the interactive
	// shell tools AFTER the worker's base list (server/assembly.go does this
	// when the agent's interactive_shell flag is on). The sandbox contract
	// must hold on the FINAL tool list regardless of wiring order.
	prev := ToolResolve
	ToolResolve = func(_ context.Context, _ string, tools []actool.CoreTool) []actool.CoreTool {
		return append(tools, actool.ShellSessionTools()...)
	}
	t.Cleanup(func() { ToolResolve = prev })

	_, prov, runErr := runSandboxWorker(t, SandboxConfig{
		Mode: "kali", BaseURL: "use-fake", APIKey: "test-key", Fallback: true,
	}, "echo hi")
	if runErr != nil {
		t.Fatalf("worker run: %v", runErr)
	}
	forbidden := map[string]bool{
		"shell_open": true, "shell_send": true, "shell_read": true,
		"shell_close": true, "shell_list": true,
		"Monitor": true, "TaskOutput": true, "TaskStop": true, "TaskList": true,
	}
	for _, n := range prov.toolNames {
		if forbidden[n] {
			t.Fatalf("sandbox mode exposed native host tool %q; tools=%v", n, prov.toolNames)
		}
	}
	if !prov.sawBash {
		t.Fatal("sandbox mode must still expose Bash (the sandbox replacement)")
	}
}

// TestWorkerOffKeepsNativeShellTools: outside sandbox mode the default tool
// surface is unchanged (no regression for the native path).
func TestWorkerOffKeepsNativeShellTools(t *testing.T) {
	fake := &sandboxFakeMCP{apiKey: "test-key"}
	srv := httptest.NewServer(fake.handler())
	t.Cleanup(srv.Close)
	prov := &bashToolProvider{command: "echo native"}
	w := NewWorker(prov, "test", t.TempDir(), nil, 10000, 3)
	w.SetNonStreaming(func() bool { return true })
	w.SetSandbox(SandboxConfig{Mode: "off", BaseURL: srv.URL, APIKey: "test-key"})

	d := testDB(t)
	t.Cleanup(func() { _ = d.Close() })
	expID, err := d.CreateExploration("off test", "goal")
	if err != nil {
		t.Fatal(err)
	}
	ts := d.Exploration(expID)
	iid, err := ts.AddNode(db.KindIntent, map[string]any{"summary": "run a command"}, 1, "open", "human", nil)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := ts.GetNode(iid)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.Execute(context.Background(), "w1", 42, nil, ts, intent, nil, nil, nil, nil); err != nil {
		t.Fatalf("native run: %v", err)
	}
	if !prov.sawBash {
		t.Fatal("native mode must keep Bash")
	}
}
