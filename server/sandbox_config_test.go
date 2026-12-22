package server

import (
	"testing"
	"time"

	"github.com/brasalabs6/veriforge-x/agent"
)

// TestSandboxConfigFromEnv pins the env → SandboxConfig resolution the manager
// performs at boot: mode off by default, kali mode requiring the URL, fallback
// defaulting to on, and "0" disabling it.
func TestSandboxConfigFromEnv(t *testing.T) {
	t.Setenv("VERYFORGE_SANDBOX_MODE", "")
	t.Setenv("VERYFORGE_KALI_MCP_URL", "")
	t.Setenv("VERYFORGE_KALI_MCP_KEY", "")
	t.Setenv("VERYFORGE_SANDBOX_FALLBACK", "")
	if cfg := sandboxConfigFromEnv(); cfg.Enabled() {
		t.Fatalf("default must be off, got %+v", cfg)
	}

	t.Setenv("VERYFORGE_SANDBOX_MODE", "kali")
	t.Setenv("VERYFORGE_KALI_MCP_URL", "http://kali-mcp:8789")
	t.Setenv("VERYFORGE_KALI_MCP_KEY", "secret")
	cfg := sandboxConfigFromEnv()
	if !cfg.Enabled() {
		t.Fatalf("kali mode with URL must be enabled, got %+v", cfg)
	}
	if cfg.BaseURL != "http://kali-mcp:8789" || cfg.APIKey != "secret" {
		t.Fatalf("url/key not carried: %+v", cfg)
	}
	if cfg.Fallback {
		t.Fatal("fallback must default to OFF: the veryforge container has direct internet egress, so the fallback silently removes every anonymity guarantee")
	}

	t.Setenv("VERYFORGE_SANDBOX_FALLBACK", "1")
	if cfg := sandboxConfigFromEnv(); !cfg.Fallback {
		t.Fatal("VERYFORGE_SANDBOX_FALLBACK=1 must opt into fallback")
	}

	// kali mode without a URL cannot work: it must resolve to off rather than
	// half-armed (the worker would have nowhere to send commands).
	t.Setenv("VERYFORGE_KALI_MCP_URL", "")
	if cfg := sandboxConfigFromEnv(); cfg.Enabled() {
		t.Fatalf("kali mode without URL must stay off, got %+v", cfg)
	}
}

// TestSandboxCreateTimeoutFromEnv pins VERYFORGE_SANDBOX_CREATE_TIMEOUT parsing:
// Go duration, default 120s for Cloudflare cold starts, invalid or non-positive
// values fall back to the default instead of disabling the timeout.
func TestSandboxCreateTimeoutFromEnv(t *testing.T) {
	t.Setenv("VERYFORGE_SANDBOX_MODE", "kali")
	t.Setenv("VERYFORGE_KALI_MCP_URL", "http://kali-mcp:8789")
	t.Setenv("VERYFORGE_KALI_MCP_KEY", "secret")

	t.Setenv("VERYFORGE_SANDBOX_CREATE_TIMEOUT", "")
	if got := sandboxConfigFromEnv().CreateTimeout; got != 120*time.Second {
		t.Fatalf("default CreateTimeout = %s, want 120s", got)
	}

	t.Setenv("VERYFORGE_SANDBOX_CREATE_TIMEOUT", "90s")
	if got := sandboxConfigFromEnv().CreateTimeout; got != 90*time.Second {
		t.Fatalf("explicit CreateTimeout = %s, want 90s", got)
	}

	for _, raw := range []string{"banana", "0s", "-5s", "120"} {
		t.Setenv("VERYFORGE_SANDBOX_CREATE_TIMEOUT", raw)
		if got := sandboxConfigFromEnv().CreateTimeout; got != 120*time.Second {
			t.Fatalf("invalid CreateTimeout %q = %s, want 120s", raw, got)
		}
	}
}

// TestWorkerReceivesSandboxConfig: agentsForTask injects the manager's sandbox
// config into the per-task worker (plumbing through the real bundle).
func TestWorkerReceivesSandboxConfig(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer m.Close()
	m.sandbox = agent.SandboxConfig{Mode: "kali", BaseURL: "http://kali-mcp:8789", APIKey: "k", Fallback: true, CreateTimeout: 90 * time.Second}
	task, err := m.CreateTask("sandbox plumbing", "goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = m.DeleteTask(task.ID, DeleteTaskOptions{}) }()
	s := &Server{m: m, engine: NewEngine(m), taskAgents: map[string]*taskAgentBundle{}}
	bundle := s.agentsForTask(task)
	if bundle.wk == nil {
		t.Fatal("no worker in the task bundle")
	}
	got := bundle.wk.SandboxConfig()
	if !got.Enabled() || got.BaseURL != "http://kali-mcp:8789" || got.APIKey != "k" || got.CreateTimeout != 90*time.Second {
		t.Fatalf("worker sandbox config = %+v, want the manager's config", got)
	}
}
