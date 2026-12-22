package agent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"sync"
	"time"

	"github.com/brasalabs6/veriforge-x/agent/sandboxbash"
	actool "github.com/brasalabs6/norma/tool"
)

// SandboxConfig arms the worker's Kali-sandbox Bash replacement (kali-mcp
// integration K2). Mode "kali" routes the worker's Bash tool into the task's
// dedicated Kali sandbox via the kali-mcp orchestrator; any other value keeps
// the native Bash (zero behavior change). Resolved once at server boot from
// VERYFORGE_SANDBOX_MODE / VERYFORGE_KALI_MCP_URL / VERYFORGE_KALI_MCP_KEY /
// VERYFORGE_SANDBOX_FALLBACK and injected per task worker.
type SandboxConfig struct {
	Mode     string // "kali" | anything else = off
	BaseURL  string // kali-mcp base URL (required in kali mode)
	APIKey   string // X-API-Key for the orchestrator
	Fallback bool   // true: sandbox unavailable → native Bash + warn; false: fail the run
	// CreateTimeout bounds each sandbox-create attempt. Zero = 120s default;
	// Cloudflare Containers cold starts (image pull + boot + egress probes)
	// routinely exceed the old 30s budget.
	CreateTimeout time.Duration
}

// defaultSandboxCreateTimeout is the fallback create budget when
// SandboxConfig.CreateTimeout is unset.
const defaultSandboxCreateTimeout = 120 * time.Second

// sandboxCreateTimeout resolves the effective create budget.
func (c SandboxConfig) sandboxCreateTimeout() time.Duration {
	if c.CreateTimeout > 0 {
		return c.CreateTimeout
	}
	return defaultSandboxCreateTimeout
}

// sandboxEnabled reports whether this config routes Bash into the sandbox.
func (c SandboxConfig) Enabled() bool { return c.Mode == "kali" && c.BaseURL != "" }

// sandboxLeases tracks how many concurrent runs of one task hold its sandbox.
// The engine runs N worker loops sharing ONE Worker per task, so the sandbox
// must be created on the FIRST run of a task and destroyed after the LAST run
// ends — a per-run create/delete would tear the sandbox down under the feet of
// the other concurrent intents. A create failure is remembered per task for
// the lease window so sibling runs fall back too instead of exec-ing into a
// sandbox that does not exist.
type sandboxLeases struct {
	mu     sync.Mutex
	counts map[string]int
	failed map[string]bool
}

var sandboxRef = &sandboxLeases{counts: map[string]int{}, failed: map[string]bool{}}

// acquire bumps the task's lease count and reports whether this caller is the
// first (and so must create the sandbox), or whether the task is already known
// degraded (create previously failed in this lease window).
func (l *sandboxLeases) acquire(taskID string) (first, degraded bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.counts[taskID]++
	return l.counts[taskID] == 1, l.failed[taskID]
}

// markFailed records that the sandbox could not be created; sibling runs in the
// same lease window fall back instead of exec-ing into nothing.
func (l *sandboxLeases) markFailed(taskID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.failed[taskID] = true
}

// release drops the task's lease and reports whether this caller was the last
// (and so must destroy the sandbox). The last release also clears any
// degradation so a later run retries creation from scratch.
func (l *sandboxLeases) release(taskID string) (last bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := l.counts[taskID] - 1
	if n <= 0 {
		delete(l.counts, taskID)
		delete(l.failed, taskID)
		return true
	}
	l.counts[taskID] = n
	return false
}

// SetSandbox arms or disarms the Kali-sandbox Bash replacement for this worker.
func (w *Worker) SetSandbox(cfg SandboxConfig) { w.sandbox = cfg }

// SandboxConfig returns the worker's current sandbox config (server plumbing).
func (w *Worker) SandboxConfig() SandboxConfig { return w.sandbox }

// replaceTool swaps the first tool with the given name, preserving position.
func replaceTool(tools []actool.CoreTool, name string, replacement actool.CoreTool) []actool.CoreTool {
	for i, t := range tools {
		if t.Name() == name {
			tools[i] = replacement
			return tools
		}
	}
	return append(tools, replacement)
}

// errSandboxUnavailable is the fail-closed error returned when the sandbox
// cannot be established and fallback is disabled.
var errSandboxUnavailable = errors.New("sandbox unavailable and VERYFORGE_SANDBOX_FALLBACK=0: refusing to run worker Bash on the host")

// sandboxTaskID renders the per-task sandbox identity.
func sandboxTaskID(taskID int64) string { return "task-" + strconv.FormatInt(taskID, 10) }

// sandboxSleep waits d unless ctx fires first; false = ctx cancelled.
func sandboxSleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// beginSandbox establishes the task's sandbox for this run. It returns the
// Bash replacement tool on success. On failure it returns the fallback tool
// (native Bash, with a warning logged) or an error when fallback is off.
// The returned release func must be called when the run ends; it destroys the
// sandbox once the last concurrent run of the task has finished.
func (w *Worker) beginSandbox(ctx context.Context, taskID int64) (bash actool.CoreTool, release func(), err error) {
	cfg := w.sandbox
	id := sandboxTaskID(taskID)
	createTimeout := cfg.sandboxCreateTimeout()
	client := sandboxbash.NewClient(sandboxbash.Config{BaseURL: cfg.BaseURL, APIKey: cfg.APIKey, Timeout: createTimeout})

	first, degraded := sandboxRef.acquire(id)
	if first {
		// Create with one retry: a transient orchestrator hiccup must not
		// silently degrade the whole task into host execution. The retry
		// backoff honors ctx so a cancelled run does not linger.
		var createErr error
		for attempt := 1; attempt <= 2; attempt++ {
			createCtx, cancel := context.WithTimeout(ctx, createTimeout)
			createErr = client.Ensure(createCtx, id)
			cancel()
			if createErr == nil || ctx.Err() != nil {
				break
			}
			if !sandboxSleep(ctx, 2*time.Second) {
				break
			}
		}
		if createErr != nil {
			// Keep the lease but mark the task degraded: siblings that
			// acquired in this window fall back instead of exec-ing into a
			// sandbox that does not exist. The marker clears when the last
			// lease holder releases, so a later run retries creation.
			sandboxRef.markFailed(id)
			if cfg.Fallback {
				log.Printf("[sandbox] task %s: create failed (%v); falling back to native Bash", id, createErr)
				return nil, func() { sandboxRef.release(id) }, nil
			}
			sandboxRef.release(id)
			return nil, nil, fmt.Errorf("%w: %v", errSandboxUnavailable, createErr)
		}
	} else if degraded {
		// A sibling's create already failed in this lease window: the sandbox
		// does not exist, so exec would 404. Apply the same fallback policy;
		// the release still drops this sibling's lease so the window closes.
		if cfg.Fallback {
			return nil, func() { sandboxRef.release(id) }, nil
		}
		sandboxRef.release(id)
		return nil, nil, errSandboxUnavailable
	}

	release = func() {
		if sandboxRef.release(id) {
			// Last run of the task: destroy the sandbox. Best-effort with a
			// bounded timeout; the orchestrator's TTL reaper is the backstop.
			delCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := client.Release(delCtx, id); err != nil {
				log.Printf("[sandbox] task %s: release failed (%v); the orchestrator reaper will clean up", id, err)
			}
		}
	}
	return sandboxbash.New(sandboxbash.Config{BaseURL: cfg.BaseURL, APIKey: cfg.APIKey}, taskID), release, nil
}
