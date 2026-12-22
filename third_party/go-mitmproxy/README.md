# go-mitmproxy (vendored fork)

Upstream: `github.com/lqqyt2423/go-mitmproxy` v1.9.2 (MIT). Vendored as a
`replace` in the root `go.mod` because the chainbox integration needs two hooks
the released library does not expose.

Only `proxy/`, `cert/` and `internal/helper/` are vendored — the parts the
recording proxy actually uses. `addon/`, `cmd/`, `web/`, `docs/`, `examples/`
and the upstream tests are not.

## Why a fork

The VeryForge MITM is the only component that sees inside the tunnels, so it is the
one that must (a) tell the chainbox which task a tunnel belongs to and (b)
record which egress route served it. Both facts live on the proxy-to-proxy hop:

- the task identity is the `Proxy-Authorization` username the *client* sent to
  the MITM, which has to be re-emitted as `X-Chainbox-Session` on the CONNECT
  the MITM writes to the chainbox;
- the route is only reported in the *reply headers* of that CONNECT
  (`X-Chainbox-Chain`, `X-Chainbox-Chain-ID`).

`helper.GetProxyConn` built the upstream CONNECT itself and discarded the reply
headers, and `Proxy` had no hook to influence either side. The alternative was
reimplementing the upstream dial inside `traffic/`, which would have duplicated
the proxy/TLS/CONNECT handshake and diverged from the library's own dial path
used by the transparent-passthrough and WebSocket cases. Two small hooks on the
existing dial are the smaller, single-path change.

## Patch set

`internal/helper/proxy.go`

- `GetProxyConn` takes `ProxyConnOptions` instead of a bare `sslInsecure` bool:
  `ExtraHeaders` are added to the upstream CONNECT (hop-by-hop names are
  refused, so a caller cannot overwrite `Proxy-Authorization` or break the
  handshake) and `ResponseHeaders` receives the reply headers of the `200`.
  The zero value behaves exactly like v1.9.2.
- `GetProxyConn` takes the SOCKS5 branch for `socks5h` as well as `socks5`.
  x/net/proxy's SOCKS5 dialer always sends a hostname target as a domain
  (ATYP 0x03), so resolution happens at the proxy — the `socks5h` semantics.
  Without this, a `socks5h://` upstream fell into the HTTP-CONNECT branch and
  the handshake failed (capture-on egress broke).

`internal/helper/helper.go`

- `portMap` knows `socks5h` (default 1080), so a portless `socks5h://` upstream
  URL still yields a dialable address.

`proxy/proxy.go`

- `SetUpstreamConnectHeaders(func(*ConnContext) http.Header)` — headers for the
  upstream CONNECT, derived per connection.
- `SetUpstreamConnectReply(func(*ConnContext, http.Header))` — the reply
  headers, reported even when the upstream refuses the tunnel.

`proxy/connection.go`

- `ClientConn.ProxyUser` — the username from the client's
  `Proxy-Authorization` (Basic), set once when the request is accepted.
- `ConnContext.ChainID` / `ChainName` — the route reported by the upstream.

`proxy/entry.go`

- Extract the client's proxy username on every proxied request (CONNECT and
  absolute-form alike) before anything dials.
- `isProxyHopHeader` — `Proxy-Authorization`/`Proxy-Connection` are consumed by
  the proxy and never forwarded.

`proxy/attacker.go`

- Skip proxy-hop headers when rebuilding the request sent to the target, so the
  proxy's credentials (and the per-task identity) cannot leak to the target.

## Upgrading

Re-apply the five patches above onto the new upstream tag, keep the module path
as `github.com/lqqyt2423/go-mitmproxy`, and run
`go test ./traffic/... ./agent/... ./server/...`. The chainbox contract is
covered by `traffic/chainbox_test.go`, which fails loudly if a hook stops
working.
