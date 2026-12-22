package agent

import (
	"net/url"
	"strings"
	"testing"
)

func TestProxyEnvEmptyIsNil(t *testing.T) {
	if env := proxyEnv("", "", 0); env != nil {
		t.Fatalf("proxyEnv(\"\", \"\") = %v, want nil (direct)", env)
	}
	// A task id must not conjure a proxy out of nothing: no proxy address means
	// direct, so there is no URL to carry the identity on.
	if env := proxyEnv("", "", 42); env != nil {
		t.Fatalf("proxyEnv(\"\", \"\", 42) = %v, want nil (direct)", env)
	}
}

func TestProxyEnvSetsAllProxyForSocks5(t *testing.T) {
	// Capture-off egress path: a socks5 proxy, no MITM CA. ALL_PROXY must be set
	// (curl reads socks5 only from there), and no CA vars should appear. The
	// scheme is upgraded to socks5h so the exit resolves DNS (F9).
	env := proxyEnv("socks5://10.0.0.1:1080", "", 0)
	has := func(prefix string) bool {
		for _, e := range env {
			if strings.HasPrefix(e, prefix) {
				return true
			}
		}
		return false
	}
	for _, want := range []string{"HTTP_PROXY=", "HTTPS_PROXY=", "ALL_PROXY=", "all_proxy="} {
		if !has(want) {
			t.Errorf("proxyEnv missing %s: %v", want, env)
		}
	}
	for _, e := range env {
		if strings.HasPrefix(e, "ALL_PROXY=") && e != "ALL_PROXY=socks5h://10.0.0.1:1080" {
			t.Errorf("ALL_PROXY = %q, want the socks5h form", e)
		}
	}
	if has("SSL_CERT_FILE=") || has("CURL_CA_BUNDLE=") {
		t.Errorf("proxyEnv without CA must not inject CA vars: %v", env)
	}
}

func TestProxyEnvInjectsCAWhenRecording(t *testing.T) {
	env := proxyEnv("http://127.0.0.1:8788", "/data/ca.pem", 0)
	has := func(prefix string) bool {
		for _, e := range env {
			if strings.HasPrefix(e, prefix) {
				return true
			}
		}
		return false
	}
	for _, want := range []string{"SSL_CERT_FILE=", "CURL_CA_BUNDLE=", "REQUESTS_CA_BUNDLE=", "NODE_EXTRA_CA_CERTS="} {
		if !has(want) {
			t.Errorf("proxyEnv with CA missing %s: %v", want, env)
		}
	}
}

// TestProxyEnvCarriesTaskAsUsername is CB-ROT-002's client half: the task id
// rides the proxy URL as its username so every HTTP client emits
// Proxy-Authorization on CONNECT without tool-specific flags. The CA is present
// because that is what marks the proxy as the recording MITM.
func TestProxyEnvCarriesTaskAsUsername(t *testing.T) {
	const addr = "http://127.0.0.1:8788"
	env := proxyEnv(addr, "/data/ca.pem", 4711)
	values := map[string]string{}
	for _, e := range env {
		if k, v, ok := strings.Cut(e, "="); ok {
			values[k] = v
		}
	}
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "ALL_PROXY", "all_proxy"} {
		raw, ok := values[key]
		if !ok {
			t.Fatalf("proxyEnv missing %s: %v", key, env)
		}
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("%s=%q is not a URL: %v", key, raw, err)
		}
		if got := u.User.Username(); got != "task-4711" {
			t.Fatalf("%s username = %q, want task-4711", key, got)
		}
		if pw, _ := u.User.Password(); pw != "x" {
			t.Fatalf("%s password = %q, want the x placeholder", key, pw)
		}
		// The identity must not disturb where the client connects.
		if u.Host != "127.0.0.1:8788" || u.Scheme != "http" {
			t.Fatalf("%s host/scheme = %s/%s, want http://127.0.0.1:8788", key, u.Scheme, u.Host)
		}
	}
}

// TestProxyEnvTaskZeroKeepsURLUnchanged pins the fallback: no task id means the
// proxy URL is exactly what the manager handed over (today's behaviour).
func TestProxyEnvTaskZeroKeepsURLUnchanged(t *testing.T) {
	const addr = "http://127.0.0.1:8788"
	for _, e := range proxyEnv(addr, "", 0) {
		if strings.HasPrefix(e, "HTTP_PROXY=") && e != "HTTP_PROXY="+addr {
			t.Fatalf("HTTP_PROXY = %q, want %q", e, "HTTP_PROXY="+addr)
		}
	}
}

// TestProxyEnvTaskPreservesSocks5 covers the capture-off egress path: a socks5
// proxy URL already carrying credentials keeps them, and the task identity is
// not layered on top (the SOCKS5 username IS the chainbox identity there). The
// scheme is upgraded to socks5h so DNS resolves at the exit (F9).
func TestProxyEnvTaskPreservesSocks5(t *testing.T) {
	const addr = "socks5://veryforge:secret@10.0.0.1:1080"
	const want = "socks5h://veryforge:secret@10.0.0.1:1080"
	for _, e := range proxyEnv(addr, "", 99) {
		if strings.HasPrefix(e, "ALL_PROXY=") {
			if e != "ALL_PROXY="+want {
				t.Fatalf("ALL_PROXY = %q, want the credentials preserved as %q", e, "ALL_PROXY="+want)
			}
			return
		}
	}
	t.Fatal("proxyEnv did not set ALL_PROXY")
}

// TestProxyEnvTaskSkippedWithoutCA pins the capture-off HTTP egress path: with
// no MITM CA the proxy is a plain forwarder, so the task identity stays off.
func TestProxyEnvTaskSkippedWithoutCA(t *testing.T) {
	const addr = "http://10.0.0.1:9000"
	for _, e := range proxyEnv(addr, "", 7) {
		if strings.HasPrefix(e, "HTTP_PROXY=") && e != "HTTP_PROXY="+addr {
			t.Fatalf("HTTP_PROXY = %q, want %q (no MITM, no identity)", e, "HTTP_PROXY="+addr)
		}
	}
}

// TestProxyEnvSocks5BecomesSocks5h — F9: on the capture-off path a socks5
// global proxy goes straight into the agent's bash env. curl resolves the
// target DNS LOCALLY for socks5:// and only resolves remotely for socks5h://,
// so emitting socks5 leaks the target name from the VeryForge host's resolver.
// proxyEnv must rewrite socks5:// → socks5h:// (credentials preserved); an
// explicit socks5h is kept as-is; http/https are untouched.
func TestProxyEnvSocks5BecomesSocks5h(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"socks5://10.0.0.1:1080", "socks5h://10.0.0.1:1080"},
		{"socks5://user:pass@10.0.0.1:1080", "socks5h://user:pass@10.0.0.1:1080"},
		{"socks5h://user:pass@10.0.0.1:1080", "socks5h://user:pass@10.0.0.1:1080"},
	}
	for _, c := range cases {
		env := proxyEnv(c.in, "", 0)
		for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "ALL_PROXY", "all_proxy"} {
			want := key + "=" + c.want
			found := false
			for _, e := range env {
				if e == want {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("proxyEnv(%q): missing %s (env %v)", c.in, want, env)
			}
		}
	}
}

// TestProxyEnvHTTPProxyUntouched pins that the socks5h rewrite only rewrites
// socks: an http:// egress proxy must reach tools exactly as configured.
func TestProxyEnvHTTPProxyUntouched(t *testing.T) {
	const addr = "http://10.0.0.1:9000"
	for _, e := range proxyEnv(addr, "", 0) {
		if strings.HasPrefix(e, "ALL_PROXY=") && e != "ALL_PROXY="+addr {
			t.Fatalf("ALL_PROXY = %q, want %q", e, "ALL_PROXY="+addr)
		}
	}
}

// TestProxyEnvSocks5RewriteKeepsCredentials pins the rewrite on the path where
// a task id is present but no CA (capture off): credentials ride along.
func TestProxyEnvSocks5RewriteKeepsCredentials(t *testing.T) {
	const addr = "socks5://veryforge:secret@10.0.0.1:1080"
	const want = "ALL_PROXY=socks5h://veryforge:secret@10.0.0.1:1080"
	for _, e := range proxyEnv(addr, "", 99) {
		if strings.HasPrefix(e, "ALL_PROXY=") {
			if e != want {
				t.Fatalf("ALL_PROXY = %q, want %q", e, want)
			}
			return
		}
	}
	t.Fatal("proxyEnv did not set ALL_PROXY")
}
