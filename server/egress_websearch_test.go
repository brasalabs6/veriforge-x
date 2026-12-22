package server

import (
	"testing"
)

// TestWebSearchProxyDefaultsToEgress is the fail-closed contract for the search
// backend's egress: with no dedicated web_search_proxy configured, search must
// ride the same proxy as every other target-facing request instead of dialing
// direct from the server's own address.
func TestWebSearchProxyDefaultsToEgress(t *testing.T) {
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

	// No dedicated search proxy, no global proxy, capture off → nothing to inherit.
	if err := m.SetTrafficEnabled(false); err != nil {
		t.Fatal(err)
	}
	if err := m.SetWebSearch(true, "ddgs", nil, nil, ptr("")); err != nil {
		t.Fatal(err)
	}
	if err := m.SetGlobalProxy(""); err != nil {
		t.Fatal(err)
	}
	if got := m.WebSearchOpts().Proxy; got != "" {
		t.Fatalf("search proxy = %q, want empty when no egress proxy is configured", got)
	}

	// A global proxy is configured → search inherits it.
	const global = "socks5h://user:pass@127.0.0.1:1080"
	if err := m.SetGlobalProxy(global); err != nil {
		t.Fatal(err)
	}
	if got := m.WebSearchOpts().Proxy; got != global {
		t.Fatalf("search proxy = %q, want the global proxy %q", got, global)
	}

	// Capture ON routes through the recording MITM, which is what ProxyAddr
	// reports — search must follow the same hop as bash/WebFetch.
	if err := m.SetTrafficEnabled(true); err != nil {
		t.Fatal(err)
	}
	if got, want := m.WebSearchOpts().Proxy, m.ProxyAddr(); got != want {
		t.Fatalf("search proxy = %q, want ProxyAddr() %q", got, want)
	}

	// An explicit dedicated proxy always wins over the inherited one.
	const dedicated = "http://127.0.0.1:3128"
	if err := m.SetWebSearch(true, "ddgs", nil, nil, ptr(dedicated)); err != nil {
		t.Fatal(err)
	}
	if got := m.WebSearchOpts().Proxy; got != dedicated {
		t.Fatalf("search proxy = %q, want the explicit %q", got, dedicated)
	}
}

func ptr(s string) *string { return &s }
