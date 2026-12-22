# norma (vendored fork)

Upstream: `github.com/Autumn-27/norma` v0.4.4 (MIT). Vendored as a `replace`
in the root `go.mod` because the WebFetch egress contract requires removing a
fallback the released SDK ships: a direct (proxy-bypassing) retry.

The full library is vendored (minus `cmd/` and `examples/`) — unlike
go-mitmproxy, norma's packages import each other internally, so a partial
copy would not compile.

## Why a fork

ARTEX routes every target-facing fetch through an operator-configured egress
proxy (the recording MITM when capture is on, the global proxy when off).
Upstream `tool/webfetch.go` added a resilience fallback: when a proxied fetch
failed with a "proxy-caused" error (EOF, connection reset, TLS/HTTP2
mismatch…), it retried the request **directly, without the proxy and without
recording**.

A hostile target can induce exactly those errors — reset the tunnel
mid-response — to push a client onto its direct path and log its real IP.
Anonymity must never depend on the target's cooperation: with a proxy
configured, a fetch failure is final.

`WebFetchConfig` has no flag to disable the fallback, and the latest upstream
pre-release (v0.4.5-0.20261209) still ships the retry, so the behavior can
only be fixed here.

## Patch set

`tool/webfetch.go`

- Removed the direct-retry fallback and the `proxyLikelyErr` classifier that
  gated it (it existed only for the retry). With a proxy configured, a fetch
  failure is returned as-is; without a proxy nothing changed — there was
  never a fallback to take.

`tool/builtins_test.go`

- `TestWebFetchProxyFallback` (asserted the leak: dead proxy + reachable
  target must succeed via direct retry) is replaced by
  `TestWebFetchNoDirectRetryOnProxyFailure` (dead proxy + reachable target
  must FAIL, and the target must record zero direct hits).
- `TestProxyLikelyErr` removed with the classifier.

## Upgrading

Re-apply the patch above onto the new upstream tag, keep the module path as
`github.com/Autumn-27/norma`, and run `go test ./tool/...` here plus
`go vet ./... && go test ./agent/... ./server/...` in the artex root. The
egress contract is covered by `TestWebFetchNoDirectRetryOnProxyFailure`,
which fails loudly if the direct retry ever comes back.

Note: upstream v0.4.4 ships pre-existing test failures in `llm/`, `noa/` and
`noaadapter/` (present in the pristine module cache copy too); they are
unrelated to this patch. `tool/` and `agentcore/` — the packages ARTEX
consumes and this patch touches — are green.
