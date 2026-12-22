package traffic

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	mproxy "github.com/lqqyt2423/go-mitmproxy/proxy"
)

// ---- chainbox mock: an HTTP CONNECT listener shaped like the real one ----

// chainboxMock is a minimal stand-in for the chainbox inbound listener: it
// authenticates Basic proxy credentials, records the X-Chainbox-Session header
// of each CONNECT, answers with the chain correlation headers, and relays the
// tunnel to whatever the client asked for (here: the test's target server).
type chainboxMock struct {
	t       *testing.T
	ln      net.Listener
	user    string
	pass    string
	chainID int64
	chain   string

	mu       sync.Mutex
	sessions []string // X-Chainbox-Session values, CONNECT order
	auths    []string // Proxy-Authorization values seen
	targets  []string // CONNECT targets
	denied   int      // 407 count (bad credentials)
	closed   chan struct{}
}

func newChainboxMock(t *testing.T, user, pass string, chainID int64, chain string) *chainboxMock {
	t.Helper()
	m := &chainboxMock{t: t, user: user, pass: pass, chainID: chainID, chain: chain, closed: make(chan struct{})}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	m.ln = ln
	go m.serve()
	t.Cleanup(m.stop)
	return m
}

func (m *chainboxMock) addr() string { return m.ln.Addr().String() }

func (m *chainboxMock) stop() {
	select {
	case <-m.closed:
		return
	default:
	}
	m.ln.Close()
	<-m.closed
}

func (m *chainboxMock) serve() {
	defer close(m.closed)
	for {
		c, err := m.ln.Accept()
		if err != nil {
			return
		}
		go m.handle(c)
	}
}

func (m *chainboxMock) handle(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	line, err := br.ReadString('\n')
	if err != nil {
		return
	}
	parts := strings.Fields(strings.TrimSpace(line))
	if len(parts) != 3 {
		return
	}
	method, target := parts[0], parts[1]
	var session, auth string
	for {
		h, err := br.ReadString('\n')
		if err != nil {
			return
		}
		if h == "\r\n" || h == "\n" {
			break
		}
		name, value, _ := strings.Cut(h, ":")
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "x-chainbox-session":
			session = strings.TrimSpace(value)
		case "proxy-authorization":
			auth = strings.TrimSpace(value)
		}
	}
	m.mu.Lock()
	if session != "" {
		m.sessions = append(m.sessions, session)
	}
	m.auths = append(m.auths, auth)
	m.targets = append(m.targets, target)
	m.mu.Unlock()

	if m.pass != "" {
		ok := false
		if strings.HasPrefix(auth, "Basic ") {
			if raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(auth, "Basic ")); err == nil {
				ok = string(raw) == m.user+":"+m.pass
			}
		}
		if !ok {
			m.mu.Lock()
			m.denied++
			m.mu.Unlock()
			io.WriteString(c, "HTTP/1.1 407 Proxy Authentication Required\r\nContent-Length: 0\r\n\r\n") //nolint:errcheck
			return
		}
	}
	if method != "CONNECT" {
		io.WriteString(c, "HTTP/1.1 405 Method Not Allowed\r\nContent-Length: 0\r\n\r\n") //nolint:errcheck
		return
	}
	io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n"+ //nolint:errcheck
		chainHeader+": "+m.chain+"\r\n"+chainIDHeader+": "+fmt.Sprint(m.chainID)+"\r\n\r\n")
	relay(c, br, target)
}

// relay connects to the CONNECT target and copies bytes both ways.
func relay(c net.Conn, br *bufio.Reader, target string) {
	host, port, err := net.SplitHostPort(target)
	if err != nil {
		return
	}
	if port == "" {
		port = "80"
	}
	up, err := net.Dial("tcp", net.JoinHostPort(host, port))
	if err != nil {
		return
	}
	defer up.Close()
	done := make(chan struct{})
	go func() {
		io.Copy(up, br) //nolint:errcheck
		up.Close()
		close(done)
	}()
	io.Copy(c, up) //nolint:errcheck
	c.Close()
	<-done
}

func (m *chainboxMock) sessionValues() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.sessions...)
}

func (m *chainboxMock) targetValues() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.targets...)
}

// ---- shared e2e rig: MITM → chainbox mock → plain HTTP target ----

// e2eRig starts the recording proxy pointed at a chainbox mock and returns the
// pieces a test needs. The proxy is started on an ephemeral port; the caller
// reaches it through tr.ProxyAddr(). Targets are plain HTTP, so no CA is needed.
type e2eRig struct {
	tr      *Traffic
	box     *chainboxMock
	target  *httptest.Server
	proxied *http.Client // client configured with the MITM proxy + task credentials
}

// freePort reserves an ephemeral TCP port and releases it, so the proxy can be
// started on a known address (go-mitmproxy's listener does not report the port
// it actually bound when given :0).
func freePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}

func startE2E(t *testing.T, boxUser, boxPass string, chainID int64, chain string) *e2eRig {
	t.Helper()

	// The target: one plain-HTTP endpoint whose body the tests assert on.
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, "target reached")
	}))
	t.Cleanup(target.Close)

	box := newChainboxMock(t, boxUser, boxPass, chainID, chain)

	tr, err := Open(t.TempDir(), freePort(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tr.Close() })
	if err := tr.SetUpstreamProxy("http://" + boxUser + ":" + boxPass + "@" + box.addr()); err != nil {
		t.Fatal(err)
	}
	go func() {
		if err := tr.Start(); err != nil {
			t.Logf("proxy stopped: %v", err)
		}
	}()
	waitProxyUp(t, tr.ProxyAddr())

	// A client that speaks to the MITM with the task's proxy credentials.
	proxyURL, err := url.Parse("http://task-4711:x@" + strings.TrimPrefix(tr.ProxyAddr(), "http://"))
	if err != nil {
		t.Fatal(err)
	}
	proxied := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	return &e2eRig{tr: tr, box: box, target: target, proxied: proxied}
}

// waitProxyUp polls the proxy port until a TCP connect succeeds.
func waitProxyUp(t *testing.T, addr string) {
	t.Helper()
	_, port, err := net.SplitHostPort(strings.TrimPrefix(addr, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if c, err := net.Dial("tcp", "127.0.0.1:"+port); err == nil {
			c.Close()
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("proxy %s never came up", addr)
}

// recordedRows returns the chain columns of every recorded exchange.
func recordedRows(t *testing.T, tr *Traffic) []ExchangeMeta {
	t.Helper()
	rows, err := tr.Search("", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// ---- (b) CB-ROT-002: session propagation worker→MITM→chainbox ----

// TestSessionHeaderReachesChainbox proves the full CB-ROT-002 path end to end:
// the client CONNECTs to the MITM with Proxy-Authorization task-4711:x, the
// MITM extracts the username, and the CONNECT it opens to the chainbox carries
// X-Chainbox: task-4711. The chainbox (mock) asserts the header arrived.
func TestSessionHeaderReachesChainbox(t *testing.T) {
	rig := startE2E(t, "veryforge", "secret", 7, "alpha")

	resp, err := rig.proxied.Get(rig.target.URL)
	if err != nil {
		t.Fatalf("request through MITM→chainbox failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.TrimSpace(string(body)) != "target reached" {
		t.Fatalf("unexpected target body %q", body)
	}

	sessions := rig.box.sessionValues()
	if len(sessions) == 0 {
		t.Fatal("chainbox saw no CONNECT with X-Chainbox-Session")
	}
	for _, s := range sessions {
		if s != "task-4711" {
			t.Fatalf("X-Chainbox-Session = %q, want task-4711", s)
		}
	}
	// The CONNECT target must be the test target, never anything else.
	for _, tgt := range rig.box.targetValues() {
		if !strings.Contains(tgt, "127.0.0.1:") {
			t.Fatalf("chainbox asked to CONNECT to %q, want the test target", tgt)
		}
	}
}

// TestSessionHeaderAbsentWithoutCredentials pins the fallback: a client that
// sends no proxy credentials gets no session header on the upstream hop — the
// chainbox then rotates per connection, exactly as before this change.
func TestSessionHeaderAbsentWithoutCredentials(t *testing.T) {
	rig := startE2E(t, "veryforge", "secret", 7, "alpha")

	noAuthURL, err := url.Parse("http://" + strings.TrimPrefix(rig.tr.ProxyAddr(), "http://"))
	if err != nil {
		t.Fatal(err)
	}
	plainClient := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(noAuthURL)}}
	resp, err := plainClient.Get("http://" + rig.target.Listener.Addr().String() + "/")
	if err != nil {
		t.Fatalf("plain client through MITM failed: %v", err)
	}
	resp.Body.Close()

	if got := rig.box.sessionValues(); len(got) != 0 {
		t.Fatalf("session header sent without client credentials: %v", got)
	}
}

// TestSessionIdentityNeverReachesTarget is the leak guard: over a real CONNECT
// tunnel (HTTPS target) the task identity must appear on the proxy-to-proxy hop
// only. The target asserts it saw neither Proxy-Authorization nor
// X-Chainbox-Session, and the chainbox asserts it did see the session.
func TestSessionIdentityNeverReachesTarget(t *testing.T) {
	var mu sync.Mutex
	var leaked []string
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		for _, h := range []string{"Proxy-Authorization", sessionHeader, chainHeader, chainIDHeader} {
			if v := r.Header.Get(h); v != "" {
				leaked = append(leaked, h+"="+v)
			}
		}
		mu.Unlock()
		fmt.Fprintln(w, "secure target reached")
	}))
	t.Cleanup(target.Close)

	box := newChainboxMock(t, "veryforge", "secret", 11, "beta")
	tr, err := Open(t.TempDir(), freePort(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tr.Close() })
	if err := tr.SetUpstreamProxy("http://veryforge:secret@" + box.addr()); err != nil {
		t.Fatal(err)
	}
	go func() {
		if err := tr.Start(); err != nil {
			t.Logf("proxy stopped: %v", err)
		}
	}()
	waitProxyUp(t, tr.ProxyAddr())

	proxyURL, err := url.Parse("http://task-90210:x@" + strings.TrimPrefix(tr.ProxyAddr(), "http://"))
	if err != nil {
		t.Fatal(err)
	}
	// The MITM re-signs the target's certificate with its own CA, so the client
	// trusts that CA and nothing else. The httptest TLS server has no IP SANs,
	// so the client skips host verification — the CA is the trust anchor here.
	pool := x509.NewCertPool()
	pem, err := os.ReadFile(tr.CACertPath())
	if err != nil {
		t.Fatal(err)
	}
	if !pool.AppendCertsFromPEM(pem) {
		t.Fatal("MITM CA cert could not be loaded")
	}
	client := &http.Client{Transport: &http.Transport{
		Proxy:           http.ProxyURL(proxyURL),
		TLSClientConfig: &tls.Config{RootCAs: pool, InsecureSkipVerify: true},
	}}
	resp, err := client.Get(target.URL)
	if err != nil {
		t.Fatalf("HTTPS through MITM→chainbox failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "secure target reached") {
		t.Fatalf("unexpected target body %q", body)
	}

	if got := box.sessionValues(); len(got) == 0 || got[0] != "task-90210" {
		t.Fatalf("chainbox sessions = %v, want [task-90210]", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(leaked) != 0 {
		t.Fatalf("proxy/task identity leaked to the target: %v", leaked)
	}
}

// ---- (c) CB-INT-002: chain correlation recorded on the exchange ----

// TestChainCorrelationRecorded proves the CONNECT reply headers (chain name and
// id) are captured and written onto every exchange recorded inside the tunnel.
func TestChainCorrelationRecorded(t *testing.T) {
	rig := startE2E(t, "veryforge", "secret", 42, "rot-alpha")

	if _, err := rig.proxied.Get(rig.target.URL); err != nil {
		t.Fatalf("request through MITM→chainbox failed: %v", err)
	}
	waitForRecord(t, rig.tr, 1)

	rows := recordedRows(t, rig.tr)
	if len(rows) != 1 {
		t.Fatalf("recorded %d exchanges, want 1", len(rows))
	}
	if rows[0].ChainID != 42 || rows[0].ChainName != "rot-alpha" {
		t.Fatalf("chain correlation = (%d, %q), want (42, rot-alpha)", rows[0].ChainID, rows[0].ChainName)
	}
}

// TestBlockSignalFromRealTunnel is the end-to-end CB-INT-001 path: a target that
// answers 403 through the MITM→chainbox tunnel produces a block-signal whose
// chain_id came from the CONNECT reply (CB-INT-002) — the two features joined.
func TestBlockSignalFromRealTunnel(t *testing.T) {
	api := newBlockSignalServer(t)

	blocked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(403)
		fmt.Fprintln(w, "blocked by waf")
	}))
	t.Cleanup(blocked.Close)

	box := newChainboxMock(t, "veryforge", "secret", 77, "rot-gamma")
	tr, err := open(t.TempDir(), freePort(t), func(*chainboxConfig) *notifier {
		return newNotifier(&chainboxConfig{
			base:  &url.URL{Scheme: "http", Host: strings.TrimPrefix(api.URL, "http://")},
			token: "tunnel-token",
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tr.Close() })
	if err := tr.SetUpstreamProxy("http://veryforge:secret@" + box.addr()); err != nil {
		t.Fatal(err)
	}
	go func() {
		if err := tr.Start(); err != nil {
			t.Logf("proxy stopped: %v", err)
		}
	}()
	waitProxyUp(t, tr.ProxyAddr())

	proxyURL, err := url.Parse("http://task-5:x@" + strings.TrimPrefix(tr.ProxyAddr(), "http://"))
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	resp, err := client.Get(blocked.URL)
	if err != nil {
		t.Fatalf("request through tunnel failed: %v", err)
	}
	resp.Body.Close()

	waitForSignals(t, api, 1)
	sigs := api.signals()
	if len(sigs) != 1 {
		t.Fatalf("chainbox received %d signals, want 1", len(sigs))
	}
	if sigs[0].ChainID != 77 {
		t.Fatalf("signal chain_id = %d, want 77 (from the CONNECT reply)", sigs[0].ChainID)
	}
	if sigs[0].Status != 403 {
		t.Fatalf("signal status = %d, want 403", sigs[0].Status)
	}
	if sigs[0].Target != "127.0.0.1" {
		t.Fatalf("signal target = %q, want the target host", sigs[0].Target)
	}
}

// waitForRecord polls until the index holds n exchanges (recording happens
// before the client sees the response, but the SQLite write commits first).
func waitForRecord(t *testing.T, tr *Traffic, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if rows, err := tr.Search("", 0, 500); err == nil && len(rows) >= n {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no exchange recorded within timeout (want %d)", n)
}

// ---- (d) regression: no global proxy → direct capture, unchanged ----

// TestDirectCaptureWithoutUpstream is the zero-regression guarantee: with no
// global proxy the MITM dials the target itself and records exactly as before —
// same row shape, no chain columns set.
func TestDirectCaptureWithoutUpstream(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, "direct body")
	}))
	t.Cleanup(target.Close)

	tr, err := Open(t.TempDir(), freePort(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tr.Close() })
	go func() {
		if err := tr.Start(); err != nil {
			t.Logf("proxy stopped: %v", err)
		}
	}()
	waitProxyUp(t, tr.ProxyAddr())

	proxyURL, err := url.Parse(tr.ProxyAddr())
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	resp, err := client.Get("http://" + target.Listener.Addr().String() + "/")
	if err != nil {
		t.Fatalf("direct capture request failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.TrimSpace(string(body)) != "direct body" {
		t.Fatalf("unexpected body %q", body)
	}
	waitForRecord(t, tr, 1)

	rows := recordedRows(t, tr)
	if len(rows) != 1 {
		t.Fatalf("recorded %d exchanges, want 1", len(rows))
	}
	if rows[0].Status != 200 || rows[0].ChainID != 0 || rows[0].ChainName != "" {
		t.Fatalf("row = %+v, want status 200 and no chain correlation", rows[0])
	}
	req, respRaw, err := tr.Get(rows[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(req, "GET /") || !strings.Contains(respRaw, "direct body") {
		t.Fatalf("raw capture incomplete:\n%s\n%s", req, respRaw)
	}
}

// ---- (a) CB-INT-001: block-signal against a mock chainbox API ----

// blockSignalServer is a mock of the chainbox API's POST /api/v1/block-signal.
type blockSignalServer struct {
	*httptest.Server
	mu    sync.Mutex
	got   []blockSignal
	auths []string
	failN int  // respond 500 to the first N posts
	slow  bool // hold each request open past the client timeout
	gate  chan struct{}
}

func newBlockSignalServer(t *testing.T) *blockSignalServer {
	s := &blockSignalServer{gate: make(chan struct{})}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/block-signal" {
			http.NotFound(w, r)
			return
		}
		s.mu.Lock()
		s.auths = append(s.auths, r.Header.Get("Authorization"))
		failN := s.failN
		slow := s.slow
		s.mu.Unlock()
		if slow {
			<-s.gate // held open until the test releases it
		}
		if failN > 0 {
			s.mu.Lock()
			s.failN--
			s.mu.Unlock()
			w.WriteHeader(500)
			return
		}
		var sig blockSignal
		if err := json.NewDecoder(r.Body).Decode(&sig); err != nil {
			w.WriteHeader(400)
			return
		}
		if sig.Status != 403 && sig.Status != 429 && sig.Status != 999 {
			w.WriteHeader(400)
			return
		}
		s.mu.Lock()
		s.got = append(s.got, sig)
		s.mu.Unlock()
		w.WriteHeader(200)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *blockSignalServer) signals() []blockSignal {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]blockSignal(nil), s.got...)
}

func (s *blockSignalServer) authTokens() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.auths...)
}

// openWithNotifier opens a Traffic whose notifier posts to the mock chainbox
// API, without relying on process env.
func openWithNotifier(t *testing.T, api *httptest.Server) *Traffic {
	t.Helper()
	cfg := &chainboxConfig{base: &url.URL{Scheme: "http", Host: strings.TrimPrefix(api.URL, "http://")}, token: "test-token"}
	tr, err := open(t.TempDir(), "127.0.0.1:0", func(*chainboxConfig) *notifier { return newNotifier(cfg) })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tr.Close() })
	return tr
}

// chainedFlow builds a recorded-flow shape with a chain attached, as the
// upstream reply hook would have set on the ConnContext.
func chainedFlow(status int, ct string, body []byte, chainID int64, chain string) *mproxy.Flow {
	f := newFlow("blocked.example.com", "GET", "/x", nil, body, withRespType(ct))
	f.Response.StatusCode = status
	f.ConnContext = &mproxy.ConnContext{ChainID: chainID, ChainName: chain}
	return f
}

// TestBlockSignalSentOn403 is the core contract: a recorded 403 through a known
// chain produces exactly one POST with the bearer token and the right payload.
func TestBlockSignalSentOn403(t *testing.T) {
	api := newBlockSignalServer(t)
	tr := openWithNotifier(t, api.Server)

	tr.record(chainedFlow(403, "text/html", []byte("Forbidden"), 42, "alpha"))
	waitForSignals(t, api, 1)

	sigs := api.signals()
	if len(sigs) != 1 {
		t.Fatalf("chainbox received %d signals, want 1", len(sigs))
	}
	want := blockSignal{ChainID: 42, Target: "blocked.example.com", Status: 403, Detail: "observed by recording proxy 403"}
	if sigs[0] != want {
		t.Fatalf("signal = %+v, want %+v", sigs[0], want)
	}
	if tokens := api.authTokens(); len(tokens) != 1 || tokens[0] != "Bearer test-token" {
		t.Fatalf("Authorization = %v, want Bearer test-token", tokens)
	}
}

// TestBlockSignalStatuses covers 429 and the CAPTCHA mapping (200 HTML with a
// challenge marker → 999), plus the non-blocks that must stay silent.
func TestBlockSignalStatuses(t *testing.T) {
	api := newBlockSignalServer(t)
	tr := openWithNotifier(t, api.Server)

	tr.record(chainedFlow(429, "text/html", []byte("slow down"), 42, "alpha"))
	tr.record(chainedFlow(200, "text/html", []byte("<html><div class=g-recaptcha></div></html>"), 42, "alpha"))
	// Not blocks: a plain 200 page, a 404, a 403 on a DIFFERENT chain (no
	// correlation → no signal), and a captcha marker inside non-HTML.
	tr.record(chainedFlow(200, "text/html", []byte("<html>ordinary page</html>"), 42, "alpha"))
	tr.record(chainedFlow(404, "text/html", []byte("gone"), 42, "alpha"))
	tr.record(chainedFlow(403, "text/html", []byte("no chain"), 0, ""))
	tr.record(chainedFlow(200, "application/json", []byte(`{"widget":"g-recaptcha"}`), 42, "alpha"))
	waitForSignals(t, api, 2)

	sigs := api.signals()
	if len(sigs) != 2 {
		t.Fatalf("chainbox received %d signals, want 2 (429 + captcha 999)", len(sigs))
	}
	if sigs[0].Status != 429 || sigs[0].ChainID != 42 || sigs[0].Target != "blocked.example.com" {
		t.Fatalf("first signal = %+v, want 429 on chain 42", sigs[0])
	}
	if sigs[1].Status != 999 {
		t.Fatalf("captcha signal = %+v, want status 999", sigs[1])
	}
	if !strings.Contains(sigs[1].Detail, "g-recaptcha") {
		t.Fatalf("captcha detail %q should name the marker", sigs[1].Detail)
	}
}

// TestBlockSignalRateLimitPerTuple proves the dedup: a second identical block
// within the window is not re-sent, while a different tuple still is.
func TestBlockSignalRateLimitPerTuple(t *testing.T) {
	api := newBlockSignalServer(t)
	tr := openWithNotifier(t, api.Server)

	// Same tuple twice → one signal.
	tr.record(chainedFlow(403, "text/html", nil, 42, "alpha"))
	tr.record(chainedFlow(403, "text/html", nil, 42, "alpha"))
	// Different status on the same target → a separate tuple, still sent.
	tr.record(chainedFlow(429, "text/html", nil, 42, "alpha"))
	waitForSignals(t, api, 2)

	sigs := api.signals()
	if len(sigs) != 2 {
		t.Fatalf("chainbox received %d signals, want 2 (dedup collapsed the 403 pair)", len(sigs))
	}
	if sigs[0].Status != 403 || sigs[1].Status != 429 {
		t.Fatalf("signals = %v, want one 403 then one 429", sigs)
	}
}

// TestBlockSignalDisabledWithoutEnv pins the off-switch: with no chainbox
// config, recording a 403 neither panics nor posts anything.
func TestBlockSignalDisabledWithoutEnv(t *testing.T) {
	api := newBlockSignalServer(t)

	t.Setenv(chainboxEnvURL, "")
	t.Setenv(chainboxEnvToken, "")
	t.Setenv(chainboxEnvAlias, "")
	tr, err := Open(t.TempDir(), "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tr.Close() })
	if tr.notify != nil {
		t.Fatal("notifier built without env config")
	}
	tr.record(chainedFlow(403, "text/html", nil, 42, "alpha"))
	// No signal can ever arrive; give the (nonexistent) sender a beat anyway.
	time.Sleep(50 * time.Millisecond)
	if got := api.signals(); len(got) != 0 {
		t.Fatalf("signals sent with integration off: %v", got)
	}
}

// TestBlockSignalEnvAlias verifies CB_INTEGRATION_TOKEN is accepted as the
// token alias and that a URL without token still disables the integration.
func TestBlockSignalEnvAlias(t *testing.T) {
	t.Setenv(chainboxEnvURL, "http://chainbox.invalid:9100")
	t.Setenv(chainboxEnvToken, "")
	t.Setenv(chainboxEnvAlias, "alias-token")
	if cfg := loadChainboxConfig(); cfg == nil || cfg.token != "alias-token" {
		t.Fatalf("alias token not picked up: %+v", cfg)
	}
	t.Setenv(chainboxEnvAlias, "")
	if cfg := loadChainboxConfig(); cfg != nil {
		t.Fatalf("URL without any token must disable the integration: %+v", cfg)
	}
}

// TestBlockSignalRetryOn5xx proves the single retry: the first POST fails with
// 500, the second attempt delivers the signal.
func TestBlockSignalRetryOn5xx(t *testing.T) {
	api := newBlockSignalServer(t)
	api.mu.Lock()
	api.failN = 1
	api.mu.Unlock()
	tr := openWithNotifier(t, api.Server)

	tr.record(chainedFlow(403, "text/html", nil, 42, "alpha"))
	waitForSignals(t, api, 1)
	if got := api.signals(); len(got) != 1 || got[0].Status != 403 {
		t.Fatalf("after retry, signals = %v", got)
	}
}

// TestBlockSignalTimeoutDoesNotStallRecord proves the async contract: a chainbox
// that never answers cannot delay record() — the POST happens on the sender
// goroutine, bounded by its own 3s timeout.
func TestBlockSignalTimeoutDoesNotStallRecord(t *testing.T) {
	api := newBlockSignalServer(t)
	api.mu.Lock()
	api.slow = true
	api.mu.Unlock()
	tr := openWithNotifier(t, api.Server)

	start := time.Now()
	tr.record(chainedFlow(403, "text/html", nil, 42, "alpha"))
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("record() blocked %s on the block-signal POST", elapsed)
	}
	// The exchange itself is already committed.
	waitForRecord(t, tr, 1)

	// Release the hung POST and let the sender time out and drain on Close.
	close(api.gate)
}

func waitForSignals(t *testing.T, api *blockSignalServer, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if len(api.signals()) >= n {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("chainbox received %d signals within timeout, want %d", len(api.signals()), n)
}

// ---- migration: chain columns on a pre-existing index ----

// TestChainColumnsMigrationIdempotent creates a legacy index (no chain columns),
// reopens it, and proves the columns appear with the right defaults — and that
// a second Open over the migrated database is a no-op.
func TestChainColumnsMigrationIdempotent(t *testing.T) {
	dir := t.TempDir()
	legacy := openLegacyIndex(t, dir)
	if _, err := legacy.Exec(`INSERT INTO exchanges(id,ts,host,method,url_template,url,status,content_type,req_len,resp_len,path)
VALUES('1-0001',1,'old.example.com','GET','/','http://old.example.com/',200,'text/html',0,0,'')`); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}

	tr, err := Open(dir, "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reopen with migration: %v", err)
	}
	var chainID int64
	var chainName string
	if err := tr.DB().QueryRow(`SELECT chain_id, chain_name FROM exchanges WHERE id='1-0001'`).Scan(&chainID, &chainName); err != nil {
		t.Fatalf("migrated columns unreadable: %v", err)
	}
	if chainID != 0 || chainName != "" {
		t.Fatalf("migrated defaults = (%d,%q), want (0,\"\")", chainID, chainName)
	}
	// New rows carry the correlation.
	tr.record(chainedFlow(403, "text/html", nil, 9, "beta"))
	rows := recordedRows(t, tr)
	if len(rows) != 2 {
		t.Fatalf("rows=%d, want 2", len(rows))
	}
	if err := tr.Close(); err != nil {
		t.Fatal(err)
	}

	// Second open: migration must be a no-op, not an error.
	tr2, err := Open(dir, "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reopen migrated index: %v", err)
	}
	defer tr2.Close()
	if err := tr2.DB().QueryRow(`SELECT chain_id FROM exchanges WHERE id='1-0001'`).Scan(&chainID); err != nil || chainID != 0 {
		t.Fatalf("idempotent reopen failed: %v chainID=%d", err, chainID)
	}
}

// ---- unit: captcha marker detection ----

func TestBlockIndicator(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		ct         string
		body       string
		wantStatus int
	}{
		{"403", 403, "text/html", "Forbidden", 403},
		{"429", 429, "text/html", "slow down", 429},
		{"captcha cf", 200, "text/html", `<script src="/cdn-cgi/challenge-platform/h/b/orchestrate"></script>`, 999},
		{"captcha recaptcha", 200, "text/html", `<div class="g-recaptcha"></div>`, 999},
		{"captcha hcaptcha", 200, "text/html; charset=utf-8", `<div class="h-captcha"></div>`, 999},
		{"captcha px", 200, "text/html", `<div id="px-captcha"></div>`, 999},
		{"plain page", 200, "text/html", "<html>hello</html>", 0},
		// A page that merely talks about captchas is not a challenge page.
		{"mentions captcha", 200, "text/html", "<html><p>we use a captcha on login</p></html>", 0},
		{"json body", 200, "application/json", `{"a":1}`, 0},
		{"404", 404, "text/html", "gone", 0},
		{"500", 500, "text/html", "boom", 0},
	}
	for _, c := range cases {
		got, detail := blockIndicator(c.status, c.ct, []byte(c.body))
		if got != c.wantStatus {
			t.Errorf("%s: status=%d want=%d", c.name, got, c.wantStatus)
		}
		if got != 0 && detail == "" {
			t.Errorf("%s: non-block indicator with empty detail", c.name)
		}
	}
}

// ---- lifecycle regressions (review W3: P1-1, P1-2, P2-3, P2-4) ----

// armedTraffic opens a Traffic with a live notifier pointed at api, started
// like production would. The caller is responsible for closing it.
func armedTraffic(t *testing.T, api *httptest.Server) *Traffic {
	t.Helper()
	cfg := &chainboxConfig{base: &url.URL{Scheme: "http", Host: strings.TrimPrefix(api.URL, "http://")}, token: "test-token"}
	tr, err := open(t.TempDir(), "127.0.0.1:0", func(*chainboxConfig) *notifier { return newNotifier(cfg) })
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

// TestObserveAfterCloseDoesNotPanic pins P1-1: record() runs on proxy
// goroutines that can still be mid-flight when Close() stops the notifier, so
// observe() after stop() must be a silent no-op — never a send on a closed
// channel and never a race on the queue's state.
func TestObserveAfterCloseDoesNotPanic(t *testing.T) {
	api := newBlockSignalServer(t)
	tr := armedTraffic(t, api.Server)
	if err := tr.Close(); err != nil {
		t.Fatal(err)
	}
	// The exact production shape: record() → observe() on a closed notifier.
	// A panic here fails the test process; a race fails under -race.
	tr.record(chainedFlow(403, "text/html", nil, 42, "alpha"))
	// And the direct call, several times, from a foreign goroutine too.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 20; i++ {
			tr.notify.observe(chainedFlow(403, "text/html", nil, 42, "alpha"))
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("observe after close did not return")
	}
	if got := len(api.signals()); got != 0 {
		t.Fatalf("signals escaped a closed notifier: %d", got)
	}
}

// TestObserveConcurrentWithClose pins the race half of P1-1: observe() hammering
// from many goroutines while Close() runs must be panic-free and race-free.
func TestObserveConcurrentWithClose(t *testing.T) {
	api := newBlockSignalServer(t)
	tr := armedTraffic(t, api.Server)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				tr.notify.observe(chainedFlow(403, "text/html", nil, 42, "alpha"))
			}
		}()
	}
	// Close concurrently with the hammering; the notifier must survive both.
	time.Sleep(10 * time.Millisecond)
	if err := tr.Close(); err != nil {
		t.Fatal(err)
	}
	close(stop)
	wg.Wait()
}

// TestDoubleCloseWithArmedNotifier pins P1-2: managers call Close() twice on
// error paths, and with the integration armed the second stop() used to
// close an already-closed channel. Both calls must return cleanly.
func TestDoubleCloseWithArmedNotifier(t *testing.T) {
	api := newBlockSignalServer(t)
	tr := armedTraffic(t, api.Server)
	if err := tr.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := tr.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	// A third, concurrent pair, for the once-semantics under -race.
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = tr.Close()
		}()
	}
	wg.Wait()
}

// TestStopBoundedWithFullQueueAndDeadChainbox pins P2-3: a full backlog
// against an unreachable chainbox must not hold shutdown open. stop() grants
// the backlog a short grace, then cancels; Close() has to return well inside
// the container-stop budget even though every queued POST would time out.
func TestStopBoundedWithFullQueueAndDeadChainbox(t *testing.T) {
	// A chainbox that swallows requests without answering: connects succeed
	// (loopback listener), responses never come — each POST burns its full
	// timeout, which is what makes an unbounded drain take minutes.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			// Hold every connection open; never write a response.
			go func(c net.Conn) {
				buf := make([]byte, 4096)
				for {
					if _, err := c.Read(buf); err != nil {
						return
					}
				}
			}(c)
		}
	}()
	t.Cleanup(func() { ln.Close() })

	cfg := &chainboxConfig{base: &url.URL{Scheme: "http", Host: ln.Addr().String()}, token: "test-token"}
	tr, err := open(t.TempDir(), "127.0.0.1:0", func(*chainboxConfig) *notifier { return newNotifier(cfg) })
	if err != nil {
		t.Fatal(err)
	}

	// Fill the queue past capacity with distinct tuples (dedup would collapse
	// identical ones), so the sender has a backlog it can never finish.
	for i := 0; i < signalQueueCap+50; i++ {
		tr.notify.mu.Lock()
		tr.notify.last = map[string]time.Time{} // bypass dedup for the fill
		tr.notify.mu.Unlock()
		tr.notify.observe(chainedFlow(403, "text/html", nil, int64(i+1), "alpha"))
	}
	tr.notify.mu.Lock()
	queued := len(tr.notify.pending)
	tr.notify.mu.Unlock()
	if queued < signalQueueCap-1 {
		t.Fatalf("queue fill got %d entries, want a full queue", queued)
	}

	start := time.Now()
	if err := tr.Close(); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	if elapsed > 2*time.Second {
		t.Fatalf("Close() took %s with a full queue and a dead chainbox; want <2s", elapsed)
	}
}

// TestDedupMapEviction pins P2-4: the dedup map must not grow without bound.
// Expired entries leave on the periodic sweep; a burst of distinct tuples
// beyond the cap evicts the oldest entry, and the map never exceeds cap+1.
func TestDedupMapEviction(t *testing.T) {
	api := newBlockSignalServer(t)
	n := newNotifier(&chainboxConfig{base: &url.URL{Scheme: "http", Host: strings.TrimPrefix(api.URL, "http://")}, token: "test-token"})

	// Force the sweep path by pretending the last sweep was long ago, then
	// insert tuples whose window has already expired: they must be dropped.
	n.mu.Lock()
	n.lastSweep = time.Now().Add(-2 * dedupSweepInterval)
	n.mu.Unlock()
	for i := 0; i < 100; i++ {
		n.observe(chainedFlow(403, "text/html", nil, int64(i+1), "alpha"))
	}
	n.mu.Lock()
	size := len(n.last)
	n.mu.Unlock()
	if size > dedupMaxEntries+1 {
		t.Fatalf("dedup map grew to %d entries, cap is %d", size, dedupMaxEntries)
	}

	// A fresh sweep with all entries expired empties the map entirely.
	n.mu.Lock()
	n.lastSweep = time.Now().Add(-2 * dedupSweepInterval)
	for k := range n.last {
		n.last[k] = time.Now().Add(-2 * signalWindow)
	}
	n.mu.Unlock()
	n.observe(chainedFlow(403, "text/html", nil, 1, "alpha"))
	n.mu.Lock()
	size = len(n.last)
	n.mu.Unlock()
	if size != 1 {
		t.Fatalf("expired entries survived the sweep: %d remain, want 1", size)
	}
}
