package server

import (
	"testing"
)

// TestWebSearchProxyCA is the TLS contract for the search backend when it
// inherits the global egress proxy: when capture is ON, ProxyAddr() is the
// recording MITM, which re-signs HTTPS certificates. The inherited config must
// carry the MITM's CA, otherwise search fails TLS verification silently.
func TestWebSearchProxyCA(t *testing.T) {
	m, err := NewManager(t.TempDir(), "127.0.0.1:0")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer m.Close()

	// These settings are global rows in the shared test DB — restore them so
	// this test neither observes another test's leftovers nor leaks its own.
	savedProxy := m.GlobalProxy()
	savedCapture := m.TrafficEnabled()
	on, backend, braveKey, tavilyKey, savedSearchProxy := m.WebSearch()
	t.Cleanup(func() {
		_ = m.SetGlobalProxy(savedProxy)
		_ = m.SetTrafficEnabled(savedCapture)
		_ = m.SetWebSearch(on, backend, &braveKey, &tavilyKey, &savedSearchProxy)
	})

	// No dedicated search proxy; capture ON → search inherits the MITM and its CA.
	if err := m.SetTrafficEnabled(true); err != nil {
		t.Fatal(err)
	}
	if err := m.SetWebSearch(true, "ddgs", nil, nil, ptr("")); err != nil {
		t.Fatal(err)
	}
	opts := m.WebSearchOpts()
	if opts.Proxy != m.ProxyAddr() {
		t.Fatalf("search proxy = %q, want ProxyAddr() %q", opts.Proxy, m.ProxyAddr())
	}
	if opts.CACert != m.ProxyCACert() {
		t.Fatalf("search CA = %q, want the MITM CA %q", opts.CACert, m.ProxyCACert())
	}

	// A dedicated search proxy is its own hop — no inherited CA.
	const dedicated = "http://127.0.0.1:3128"
	if err := m.SetWebSearch(true, "ddgs", nil, nil, ptr(dedicated)); err != nil {
		t.Fatal(err)
	}
	opts = m.WebSearchOpts()
	if opts.Proxy != dedicated {
		t.Fatalf("search proxy = %q, want the dedicated %q", opts.Proxy, dedicated)
	}
	if opts.CACert != "" {
		t.Fatalf("search CA = %q, want empty when a dedicated proxy is set", opts.CACert)
	}
}
