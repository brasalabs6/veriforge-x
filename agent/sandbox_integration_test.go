//go:build integration

// E2E integration for the Kali-sandbox worker Bash (kali-mcp K2): a full
// Worker.Execute run whose Bash tool routes through a sandbox orchestrator
// speaking the kali-mcp REST contract, backed by a REAL Docker container. The
// proof is the operator's core requirement: the command executes INSIDE the
// sandbox container — its hostname is the container's, not the host's.
//
// The orchestrator here is an in-test stand-in that implements the same REST
// surface as kali-mcp v0.2 (POST /sandbox, DELETE /sandbox/{id},
// POST /sandbox/{id}/exec, GET /sandbox/{id}/output/{job}) but runs jobs with
// `docker exec` directly. This isolates the test from the K1 repo while
// exercising the real client, the real worker wiring and a real container.
//
// Run with: go test -tags integration ./agent/ -run TestIntegrationSandbox
// Needs: a reachable docker socket and any image with bash (default
// debian:bookworm-slim; override with VERYFORGE_IT_IMAGE).
package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/brasalabs6/veriforge-x/db"
)

// dockerOrchestrator implements the kali-mcp sandbox REST contract on top of
// the docker CLI: create = docker run -d --network <internal net>, exec =
// docker exec, delete = docker rm -f + network rm.
type dockerOrchestrator struct {
	mu       sync.Mutex
	image    string
	networks map[string]bool
}

func dockerAvailable(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skipf("docker CLI not available: %v", err)
	}
	out, err := exec.Command("docker", "info", "--format", "ok").CombinedOutput()
	if err != nil {
		t.Skipf("docker daemon not reachable: %v (%s)", err, strings.TrimSpace(string(out)))
	}
}

func itImage() string {
	if v := os.Getenv("VERYFORGE_IT_IMAGE"); v != "" {
		return v
	}
	return "kali-sandbox:0.1.0"
}

func (o *dockerOrchestrator) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /sandbox", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			TaskID string `json:"task_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		id := req.TaskID
		net := "sbx-" + id
		o.mu.Lock()
		_, exists := o.networks[id]
		o.mu.Unlock()
		if exists {
			_ = json.NewEncoder(w).Encode(map[string]any{"task_id": id, "state": "running"})
			return
		}
		run := func(args ...string) (string, error) {
			cmd := exec.Command(args[0], args[1:]...)
			out, err := cmd.CombinedOutput()
			return strings.TrimSpace(string(out)), err
		}
		if _, err := run("docker", "network", "create", "--internal", net); err != nil {
			http.Error(w, "create network: "+err.Error(), 500)
			return
		}
		if _, err := run("docker", "run", "-d", "--name", "kali-sbx-"+id, "--network", net, o.image, "sleep", "infinity"); err != nil {
			_, _ = run("docker", "network", "rm", net)
			http.Error(w, "create container: "+err.Error(), 500)
			return
		}
		o.mu.Lock()
		o.networks[id] = true
		o.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"task_id": id, "state": "running"})
	})
	mux.HandleFunc("DELETE /sandbox/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		_, _ = exec.Command("docker", "rm", "-f", "kali-sbx-"+id).CombinedOutput()
		_, _ = exec.Command("docker", "network", "rm", "sbx-"+id).CombinedOutput()
		o.mu.Lock()
		delete(o.networks, id)
		o.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"deleted": id})
	})
	mux.HandleFunc("POST /sandbox/{id}/exec", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var req struct {
			Command string `json:"command"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		// Run detached like the real orchestrator; output via the file the
		// command itself writes is overkill here — the real contract is
		// synchronous enough for a first poll to return the finished output.
		cmd := exec.Command("docker", "exec", "kali-sbx-"+id, "bash", "-c", req.Command)
		out, err := cmd.CombinedOutput()
		status := "done"
		exit := 0
		if err != nil {
			status = "failed"
			if ee, ok := err.(*exec.ExitError); ok {
				exit = ee.ExitCode()
			} else {
				exit = -1
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"job_id": "j1", "status": status, "output": string(out), "exit_code": exit,
		})
	})
	mux.HandleFunc("GET /sandbox/{id}/output/{job}", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"job_id": "j1", "status": "done", "output": "", "exit_code": 0,
		})
	})
	return mux
}

// TestIntegrationSandboxBashRunsInsideContainer: full worker run, sandbox mode
// on, real docker container. The model asks Bash to print the hostname; the
// tool result must be the CONTAINER's hostname (the container id), never the
// host's.
func TestIntegrationSandboxBashRunsInsideContainer(t *testing.T) {
	dockerAvailable(t)
	image := itImage()
	// Pull quietly if missing (best effort; skip on failure).
	if err := exec.Command("docker", "image", "inspect", image).Run(); err != nil {
		t.Skipf("image %s not present locally (docker pull it or set VERYFORGE_IT_IMAGE): %v", image, err)
	}

	orch := &dockerOrchestrator{image: image, networks: map[string]bool{}}
	srv := httptest.NewServer(orch.handler())
	t.Cleanup(func() {
		srv.Close()
		for id := range orch.networks {
			_, _ = exec.Command("docker", "rm", "-f", "kali-sbx-"+id).CombinedOutput()
			_, _ = exec.Command("docker", "network", "rm", "sbx-"+id).CombinedOutput()
		}
	})

	hostHostname, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}

	prov := &bashToolProvider{command: "hostname"}
	w := NewWorker(prov, "test", t.TempDir(), nil, 10000, 3)
	w.SetNonStreaming(func() bool { return true })
	w.SetSandbox(SandboxConfig{Mode: "kali", BaseURL: srv.URL, APIKey: "k", Fallback: false})

	d := testDB(t)
	t.Cleanup(func() { _ = d.Close() })
	expID, err := d.CreateExploration("it sandbox", "goal")
	if err != nil {
		t.Fatal(err)
	}
	ts := d.Exploration(expID)
	iid, err := ts.AddNode(db.KindIntent, map[string]any{"summary": "hostname"}, 1, "open", "human", nil)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := ts.GetNode(iid)
	if err != nil {
		t.Fatal(err)
	}
	_, _, runErr := w.Execute(context.Background(), "w1", 42, nil, ts, intent, nil, nil, nil, nil)
	if runErr != nil {
		t.Fatalf("worker run: %v", runErr)
	}

	results := strings.Join(prov.results, "\n")
	if results == "" {
		t.Fatal("Bash tool returned no output")
	}
	sandboxHostname := strings.TrimSpace(results)
	// The container's hostname is its container id prefix — never the host's.
	if sandboxHostname == hostHostname {
		t.Fatalf("Bash ran on the HOST (hostname %q = host hostname): the sandbox routing failed", sandboxHostname)
	}
	if len(sandboxHostname) < 6 {
		t.Fatalf("container hostname looks wrong: %q", sandboxHostname)
	}
	t.Logf("sandbox hostname = %q (host = %q)", sandboxHostname, hostHostname)

	// The sandbox must be gone after the run.
	out, err := exec.Command("docker", "ps", "-a", "--filter", "name=kali-sbx-task-42", "--format", "{{.Names}}").CombinedOutput()
	if err != nil {
		t.Fatalf("docker ps: %v", err)
	}
	if strings.TrimSpace(string(out)) != "" {
		t.Fatalf("sandbox container survived the run: %s", string(out))
	}
	// Give the release a moment in case of scheduling, then re-check.
	time.Sleep(500 * time.Millisecond)
	out, _ = exec.Command("docker", "ps", "-a", "--filter", "name=kali-sbx-task-42", "--format", "{{.Names}}").CombinedOutput()
	if strings.TrimSpace(string(out)) != "" {
		t.Fatalf("sandbox container survived the run (after grace): %s", string(out))
	}
}
