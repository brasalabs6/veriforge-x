package traffic

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	mproxy "github.com/lqqyt2423/go-mitmproxy/proxy"
)

// Chainbox integration (docs/VERYFORGE_INTEGRATION.md of the chainbox repo): the
// recording MITM is the only component that sees responses inside the tunnels,
// so it is the one that reports blocks (CB-INT-001) and records which egress
// route served each tunnel (CB-INT-002). The per-task session key rides the
// client's Proxy-Authorization username (CB-ROT-002) and is forwarded to the
// chainbox on the upstream CONNECT — never to the target.

// Header names on the upstream (proxy-to-proxy) hop. The chainbox consumes
// X-Chainbox-Session to pin the route and answers with the chain headers; the
// username itself never leaves the proxy hop.
const (
	sessionHeader = "X-Chainbox-Session"
	chainHeader   = "X-Chainbox-Chain"
	chainIDHeader = "X-Chainbox-Chain-ID"
)

// Block statuses reported to the chainbox. 403 = block, 429 = rate limit,
// 999 = CAPTCHA / JS challenge (the detection below maps HTML markers onto it).
const (
	blockStatusCaptcha = 999
	blockSignalPath    = "/api/v1/block-signal"
)

// captchaMarkers are strong indicators that a 200 text/html response is a
// CAPTCHA or JS challenge rather than the page the task asked for. Deliberately
// conservative: each marker is the literal markup a challenge widget or loader
// emits — a widget class, a loader path, a platform asset directory — so an
// ordinary page that merely discusses captchas does not trip it. Matched
// case-insensitively against the first 128 KiB of the body.
var captchaMarkers = []string{
	"cf-challenge",       // Cloudflare challenge page container (#cf-challenge-running)
	"challenge-platform", // Cloudflare challenge-platform script directory
	"g-recaptcha",        // Google reCAPTCHA widget class
	"recaptcha/api.js",   // Google reCAPTCHA loader
	"h-captcha",          // hCaptcha widget class
	"hcaptcha.com",       // hCaptcha loader domain
	"px-captcha",         // PerimeterX (HUMAN) challenge element
}

// blockDetailPrefix keeps the block-signal detail bounded: the chainbox logs
// it, so it carries the indicator, never page content.
const blockDetailPrefix = "observed by recording proxy"

// chainboxEnvURL / chainboxEnvToken are the environment variables that arm the
// integration. The token alias exists because the chainbox deployment docs
// already hand out CB_INTEGRATION_TOKEN.
const (
	chainboxEnvURL   = "VERYFORGE_CHAINBOX_URL"
	chainboxEnvToken = "VERYFORGE_CHAINBOX_TOKEN"
	chainboxEnvAlias = "CB_INTEGRATION_TOKEN"
)

const (
	// signalTimeout bounds one block-signal POST attempt, signalAttempts is the
	// total number of attempts (initial try + one retry), and signalQueueCap
	// bounds how many pending signals may pile up before new ones are dropped —
	// block signals are best-effort by contract and must never stall the
	// recorder.
	signalTimeout  = 3 * time.Second
	signalAttempts = 2
	signalQueueCap = 256
	// shutdownGrace bounds how long stop() lets the backlog drain before it
	// cancels the in-flight POST, and shutdownCancelGrace bounds the wait for
	// the sender to unwind afterwards. Together they keep a container stop
	// under two seconds even with a full queue and an unreachable chainbox:
	// 256 queued signals at two 3s attempts each would otherwise hold shutdown
	// for many minutes.
	shutdownGrace       = 1 * time.Second
	shutdownCancelGrace = 500 * time.Millisecond
	// dedupSweepInterval / dedupMaxEntries bound the dedup map. Expired tuples
	// are dropped at most once per interval (a sweep is lossless: an entry
	// older than the window can never suppress a signal again), and a burst of
	// distinct tuples is capped by evicting the oldest entry.
	dedupSweepInterval = 1 * time.Minute
	dedupMaxEntries    = 4096
)

// signalWindow is the per-tuple dedup/rate-limit window: at most one signal per
// (chain, target, status) within this span. Configurable for tests; production
// uses the default.
var signalWindow = 60 * time.Second

// setupChainbox wires the proxy's upstream hooks. It runs on every Open: the
// hooks are cheap no-ops unless an upstream proxy is configured, and the
// session key only exists when the client sent proxy credentials.
func (t *Traffic) setupChainbox() {
	t.proxy.SetUpstreamConnectHeaders(func(connCtx *mproxy.ConnContext) http.Header {
		if connCtx == nil || connCtx.ClientConn == nil || connCtx.ClientConn.ProxyUser == "" {
			return nil
		}
		return http.Header{sessionHeader: []string{connCtx.ClientConn.ProxyUser}}
	})
	t.proxy.SetUpstreamConnectReply(func(connCtx *mproxy.ConnContext, header http.Header) {
		if connCtx == nil || header == nil {
			return
		}
		id, _ := strconv.ParseInt(strings.TrimSpace(header.Get(chainIDHeader)), 10, 64)
		name := strings.TrimSpace(header.Get(chainHeader))
		if id <= 0 && name == "" {
			return
		}
		connCtx.ChainID, connCtx.ChainName = id, name
	})
}

// chainboxConfig is the resolved block-signal endpoint: URL + bearer token.
type chainboxConfig struct {
	base  *url.URL
	token string
}

// loadChainboxConfig reads the integration env vars. A missing URL or token
// disables the integration entirely (nil) - silently, so a VeryForge without the
// chainbox logs nothing new.
func loadChainboxConfig() *chainboxConfig {
	base := strings.TrimSpace(getenv(chainboxEnvURL))
	token := strings.TrimSpace(getenv(chainboxEnvToken))
	if token == "" {
		token = strings.TrimSpace(getenv(chainboxEnvAlias))
	}
	if base == "" || token == "" || !strings.HasPrefix(base, "http") {
		return nil
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return nil
	}
	return &chainboxConfig{base: u, token: token}
}

// getenv is a seam for tests.
var getenv = os.Getenv

// notifier reports block observations to the chainbox. A nil notifier is a
// disabled integration: every method is safe to call.
//
// Lifecycle: one sender goroutine drains a bounded queue. observe() runs on the
// recorder's hot path and can race with stop() during shutdown, so the queue is
// closed under the same mutex that guards the send — a send can never land on a
// closed channel — and stop() is idempotent through stopOnce. The context is
// cancelled when shutdown gives up on the backlog, so an in-flight POST aborts
// instead of holding the process open.
type notifier struct {
	cfg    *chainboxConfig
	client *http.Client

	ctx    context.Context
	cancel context.CancelFunc

	mu        sync.Mutex
	last      map[string]time.Time // dedup: tuple key -> last signal time
	lastSweep time.Time            // last expired-entry sweep
	started   bool                 // sender goroutine is running
	stopped   bool                 // no further sends; pending is closed
	pending   chan blockSignal

	stopOnce sync.Once
	done     chan struct{} // closed when the sender goroutine exits
	wg       sync.WaitGroup
}

// blockSignal is the wire payload: {"chain_id":N,"target":"host","status":S,"detail":"..."}
type blockSignal struct {
	ChainID int64  `json:"chain_id"`
	Target  string `json:"target"`
	Status  int    `json:"status"`
	Detail  string `json:"detail"`
}

// newNotifier builds the async worker behind the sink. Nil cfg means disabled.
func newNotifier(cfg *chainboxConfig) *notifier {
	if cfg == nil {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &notifier{
		cfg:       cfg,
		client:    &http.Client{Timeout: signalTimeout},
		ctx:       ctx,
		cancel:    cancel,
		last:      make(map[string]time.Time),
		lastSweep: time.Now(),
		pending:   make(chan blockSignal, signalQueueCap),
		done:      make(chan struct{}),
	}
}

// start launches the single sender goroutine.
func (n *notifier) start() {
	if n == nil {
		return
	}
	n.mu.Lock()
	n.started = true
	n.mu.Unlock()
	n.wg.Add(1)
	go n.run()
}

// stop ends the sender and returns within shutdownGrace plus a short unwind
// allowance, even when the queue is full and the chainbox is unreachable:
// block signals are best-effort and must never hold a container stop open.
// Idempotent, and safe to call concurrently with observe().
func (n *notifier) stop() {
	if n == nil {
		return
	}
	n.stopOnce.Do(func() {
		// Closing under mu is what makes observe() safe: it enqueues under the
		// same lock, so no send can happen after this close.
		n.mu.Lock()
		n.stopped = true
		close(n.pending)
		started := n.started
		n.mu.Unlock()
		if !started {
			n.cancel()
			return
		}

		grace := time.NewTimer(shutdownGrace)
		defer grace.Stop()
		select {
		case <-n.done:
			n.cancel()
			return
		case <-grace.C:
		}
		// The backlog will not drain in time. Abort the in-flight POST and let
		// the sender unwind; whatever is left is dropped, by contract.
		n.cancel()
		unwind := time.NewTimer(shutdownCancelGrace)
		defer unwind.Stop()
		select {
		case <-n.done:
		case <-unwind.C:
			// The sender is stuck in a transport call that ignores cancellation.
			// Leaving it to finish on its own is bounded by signalTimeout and
			// touches nothing the caller is about to close.
		}
	})
}

func (n *notifier) run() {
	defer n.wg.Done()
	defer close(n.done)
	for {
		// Checked before the select so a cancelled context always wins over a
		// still-drainable queue: shutdown must not spend another attempt.
		if n.ctx.Err() != nil {
			return
		}
		select {
		case <-n.ctx.Done():
			return
		case sig, ok := <-n.pending:
			if !ok {
				return
			}
			n.post(sig)
		}
	}
}

// observe classifies one recorded response and queues a signal when it is a
// block the chainbox should know about. Called from record()'s hot path: it
// only ever classifies and enqueues, never posts inline.
func (n *notifier) observe(f *mproxy.Flow) {
	if n == nil || f == nil || f.Request == nil || f.Request.URL == nil || f.Response == nil {
		return
	}
	status, detail := blockIndicator(f.Response.StatusCode, f.Response.Header.Get("Content-Type"), f.Response.Body)
	if status == 0 {
		return
	}
	chainID, _ := flowChain(f)
	if chainID <= 0 {
		return // no known route → nothing to attribute the block to
	}
	target := f.Request.URL.Hostname()
	key := fmt.Sprintf("%d|%s|%d", chainID, target, status)
	now := time.Now()

	n.mu.Lock()
	defer n.mu.Unlock()
	if n.stopped {
		return // shutdown already closed the queue
	}
	n.sweepLocked(now)
	if last, ok := n.last[key]; ok && now.Sub(last) < signalWindow {
		return
	}
	n.last[key] = now
	select {
	case n.pending <- blockSignal{ChainID: chainID, Target: target, Status: status, Detail: detail}:
	default: // queue full: drop, the next occurrence retries after the window
	}
}

// sweepLocked keeps the dedup map bounded. Entries older than the window can
// never suppress a signal again, so dropping them is lossless; the sweep runs
// at most once per dedupSweepInterval, and a hard cap evicts the oldest entry
// when a burst of distinct tuples outpaces the interval. Callers hold mu.
func (n *notifier) sweepLocked(now time.Time) {
	if len(n.last) == 0 {
		return
	}
	if now.Sub(n.lastSweep) >= dedupSweepInterval || len(n.last) >= dedupMaxEntries {
		for key, seen := range n.last {
			if now.Sub(seen) >= signalWindow {
				delete(n.last, key)
			}
		}
		n.lastSweep = now
	}
	if len(n.last) <= dedupMaxEntries {
		return
	}
	// observe() inserts one entry per call, so at most one eviction is needed.
	// Evicting the oldest keeps the newest tuples — the ones still inside the
	// window and therefore still able to suppress a duplicate.
	oldestKey, oldest := "", time.Time{}
	for key, seen := range n.last {
		if oldestKey == "" || seen.Before(oldest) {
			oldestKey, oldest = key, seen
		}
	}
	if oldestKey != "" {
		delete(n.last, oldestKey)
	}
}

// blockIndicator maps a recorded response onto the chainbox's block statuses.
// 0 means "not a block". A 200 text/html body is scanned for challenge markers
// only — challenge pages are HTML, and scanning every binary or JSON body for
// widget names would be both slow and false-positive-prone.
func blockIndicator(status int, contentType string, body []byte) (int, string) {
	switch status {
	case http.StatusForbidden:
		return http.StatusForbidden, blockDetailPrefix + " 403"
	case http.StatusTooManyRequests:
		return http.StatusTooManyRequests, blockDetailPrefix + " 429"
	case http.StatusOK:
		ct := strings.ToLower(strings.TrimSpace(contentType))
		if !strings.HasPrefix(ct, "text/html") {
			return 0, ""
		}
		scan := body
		if len(scan) > 128*1024 {
			scan = scan[:128*1024] // challenge markers sit early in the page
		}
		lower := strings.ToLower(string(scan))
		for _, m := range captchaMarkers {
			if strings.Contains(lower, m) {
				return blockStatusCaptcha, blockDetailPrefix + " captcha marker " + m
			}
		}
	}
	return 0, ""
}

// post delivers one signal, retrying once when the attempt failed or the
// chainbox answered 5xx. A 4xx is final: the payload or token is wrong and
// retrying would only repeat the rejection. The request carries the notifier's
// context, so shutdown aborts an in-flight attempt instead of waiting it out.
func (n *notifier) post(sig blockSignal) {
	body, err := json.Marshal(sig)
	if err != nil {
		return
	}
	endpoint := *n.cfg.base
	endpoint.Path = strings.TrimRight(endpoint.Path, "/") + blockSignalPath
	for attempt := 0; attempt < signalAttempts; attempt++ {
		if n.ctx.Err() != nil {
			return // shutting down: stop spending attempts on the backlog
		}
		req, err := http.NewRequestWithContext(n.ctx, http.MethodPost, endpoint.String(), bytes.NewReader(body))
		if err != nil {
			return
		}
		req.Header.Set("Authorization", "Bearer "+n.cfg.token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := n.client.Do(req)
		if err != nil {
			continue
		}
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096)) //nolint:errcheck // best-effort drain
		resp.Body.Close()                                    //nolint:errcheck // best-effort
		if resp.StatusCode < 500 {
			return
		}
	}
}
