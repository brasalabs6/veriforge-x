package server

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
)

// logCapture installs a process-wide log writer and returns the collected
// lines plus a restore func. The writer is safe for use by background
// goroutines that outlive the test (the MITM proxy logs asynchronously), and
// restore must be called before the test's Manager is closed so late writes
// land on stderr instead of a freed buffer.
func logCapture() (lines func() []string, restore func()) {
	var mu sync.Mutex
	var buf []string
	log.SetOutput(syncWriter{mu: &mu, buf: &buf})
	return func() []string {
			mu.Lock()
			defer mu.Unlock()
			out := make([]string, len(buf))
			copy(out, buf)
			return out
		}, func() { log.SetOutput(os.Stderr) }
}

// syncWriter is a concurrency-safe io.Writer for logCapture.
type syncWriter struct {
	mu  *sync.Mutex
	buf *[]string
}

func (w syncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	*w.buf = append(*w.buf, string(p))
	return len(p), nil
}

// TestEgressVisibilityFailClosed is the fail-closed egress contract from the
// leak audit: capture ON + empty global proxy means the recording MITM dials
// targets directly, so every recorded request carries the server's real IP.
// The state must be VISIBLE, not silently accepted:
//   - a high-visibility WARN when the state is entered,
//   - upstream_configured=false in GET /api/health,
//   - anonymized=false in GET /api/settings.
//
// With a proxy configured the same surfaces report the anonymized state.
func TestEgressVisibilityFailClosed(t *testing.T) {
	m, err := NewManager(t.TempDir(), "127.0.0.1:0")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer m.Close()

	// The settings under test are process-global rows in the shared test DB —
	// save and restore them so this test neither observes another test's
	// leftover state nor leaks its own.
	savedProxy := m.GlobalProxy()
	savedCapture := m.TrafficEnabled()
	t.Cleanup(func() {
		_ = m.SetGlobalProxy(savedProxy)
		_ = m.SetTrafficEnabled(savedCapture)
	})

	logs, restore := logCapture()
	defer restore()

	// capture ON, global proxy EMPTY → the de-anonymized state.
	if err := m.SetTrafficEnabled(true); err != nil {
		t.Fatal(err)
	}
	if err := m.SetGlobalProxy(""); err != nil {
		t.Fatal(err)
	}

	var joined string
	for _, l := range logs() {
		joined += l + "\n"
	}
	if !strings.Contains(joined, "WARN") || !strings.Contains(joined, "real IP") {
		t.Fatalf("entering the exposed state must log a high-visibility WARN about the real-IP exposure, got:\n%s", joined)
	}

	s := New(context.Background(), m, t.TempDir(), t.TempDir(), t.TempDir())
	h := s.Handler()
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string) map[string]any {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d", path, rec.Code)
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("GET %s decode: %v", path, err)
		}
		return out
	}

	if got, _ := get("/api/health")["upstream_configured"].(bool); got {
		t.Fatal("health.upstream_configured must be false with capture on and empty global proxy")
	}
	settings := get("/api/settings")
	if got, _ := settings["anonymized"].(bool); got {
		t.Fatal("settings.anonymized must be false with capture on and empty global proxy")
	}

	// Configuring an upstream flips every surface to the anonymized state.
	if err := m.SetGlobalProxy("socks5h://user:pass@127.0.0.1:1080"); err != nil {
		t.Fatal(err)
	}
	if got, _ := get("/api/health")["upstream_configured"].(bool); !got {
		t.Fatal("health.upstream_configured must be true once a global proxy is set")
	}
	if got, _ := get("/api/settings")["anonymized"].(bool); !got {
		t.Fatal("settings.anonymized must be true once a global proxy is set")
	}
}

// TestEgressBootWarn covers the boot path: a Manager started with capture ON
// and no global proxy (the persisted state) must WARN at startup.
func TestEgressBootWarn(t *testing.T) {
	m, err := NewManager(t.TempDir(), "127.0.0.1:0")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	// Global settings rows are shared across tests — restore them so this
	// test neither observes another test's leftovers nor leaks its own.
	savedProxy := m.GlobalProxy()
	savedCapture := m.TrafficEnabled()
	t.Cleanup(func() {
		_ = m.SetGlobalProxy(savedProxy)
		_ = m.SetTrafficEnabled(savedCapture)
	})
	// Persist the exposed state, close, then boot a second Manager on the same
	// settings and assert the boot WARN.
	if err := m.SetTrafficEnabled(true); err != nil {
		m.Close()
		t.Fatal(err)
	}
	if err := m.SetGlobalProxy(""); err != nil {
		m.Close()
		t.Fatal(err)
	}
	logs, restore := logCapture()
	m2, err := NewManager(t.TempDir(), "127.0.0.1:0")
	restore()
	if err != nil {
		m.Close()
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer m2.Close()
	m.Close()

	var joined string
	for _, l := range logs() {
		joined += l + "\n"
	}
	if !strings.Contains(joined, "WARN") || !strings.Contains(joined, "real IP") {
		t.Fatalf("boot with capture on and empty global proxy must WARN about the real-IP exposure, got:\n%s", joined)
	}
}
