package server

import (
	"log"
	"os"
	"strings"
	"time"

	"github.com/brasalabs6/veriforge-x/agent"
)

// defaultSandboxCreateTimeout matches agent's default: Cloudflare Containers
// cold starts (image pull + boot + egress probes) can exceed the old 30s.
const defaultSandboxCreateTimeout = 120 * time.Second

// Kali sandbox mode (kali-mcp integration K2): when armed, the worker's Bash
// tool executes inside the task's dedicated Kali sandbox instead of the VeryForge
// container. Resolved once at boot from the environment; planner/mainagent/
// chat keep the native Bash — the sandbox belongs to the worker's probing.
//
//	VERYFORGE_SANDBOX_MODE     "kali" to arm; anything else (default) = off
//	VERYFORGE_KALI_MCP_URL      kali-mcp base URL (required in kali mode)
//	VERYFORGE_KALI_MCP_KEY      X-API-Key for the orchestrator
//	VERYFORGE_SANDBOX_FALLBACK  "1" = fall back to native Bash + warn when the
//	                        sandbox is unavailable. DEFAULT (unset/"0") =
//	                        fail the run. The veryforge container has DIRECT
//	                        internet egress (live-audit: curl --noproxy
//	                        succeeds there), so the fallback silently
//	                        removes every anonymity guarantee — it must be a
//	                        deliberate opt-in, never the default.
func sandboxConfigFromEnv() agent.SandboxConfig {
	cfg := agent.SandboxConfig{
		Mode:     strings.TrimSpace(os.Getenv("VERYFORGE_SANDBOX_MODE")),
		BaseURL:  strings.TrimSpace(os.Getenv("VERYFORGE_KALI_MCP_URL")),
		APIKey:   os.Getenv("VERYFORGE_KALI_MCP_KEY"),
		Fallback: strings.TrimSpace(os.Getenv("VERYFORGE_SANDBOX_FALLBACK")) == "1",
	}
	// VERYFORGE_SANDBOX_CREATE_TIMEOUT: Go duration bounding each create attempt.
	// Unset, invalid or non-positive values resolve to the 120s default so a
	// typo never disables the timeout.
	cfg.CreateTimeout = defaultSandboxCreateTimeout
	if raw := strings.TrimSpace(os.Getenv("VERYFORGE_SANDBOX_CREATE_TIMEOUT")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			log.Printf("[sandbox] invalid VERYFORGE_SANDBOX_CREATE_TIMEOUT=%q - using default %s", raw, defaultSandboxCreateTimeout)
		} else {
			cfg.CreateTimeout = d
		}
	}
	// A mode without its orchestrator would arm a worker whose Bash has
	// nowhere to go; resolve to off and say so loudly at boot.
	if cfg.Mode == "kali" && cfg.BaseURL == "" {
		log.Printf("[sandbox] VERYFORGE_SANDBOX_MODE=kali without VERYFORGE_KALI_MCP_URL - sandbox mode disabled")
		return agent.SandboxConfig{}
	}
	return cfg
}
