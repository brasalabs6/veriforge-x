package helper

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/proxy"
)

// ProxyConnOptions carries what the caller wants added to the upstream CONNECT
// and what it wants back from the upstream proxy's reply. The zero value keeps
// the historical behaviour: credentials from the proxy URL only, reply headers
// discarded.
type ProxyConnOptions struct {
	// SSLInsecure skips verification of an https:// upstream proxy's certificate.
	SSLInsecure bool
	// ExtraHeaders are written on the CONNECT request the proxy sends upstream.
	// Reserved hop-by-hop names (Proxy-Authorization, Host, Content-Length,
	// Transfer-Encoding, Connection) are ignored so a caller cannot break the
	// tunnel handshake or leak the proxy's own credentials.
	ExtraHeaders http.Header
	// ResponseHeaders, when non-nil, receives the headers of the upstream
	// proxy's 200 reply. SOCKS5 has no CONNECT reply, so it is left untouched
	// on that path.
	ResponseHeaders http.Header
}

// reservedConnectHeaders are never taken from ProxyConnOptions.ExtraHeaders.
var reservedConnectHeaders = map[string]struct{}{
	"Proxy-Authorization": {},
	"Proxy-Connection":    {},
	"Host":                {},
	"Content-Length":      {},
	"Transfer-Encoding":   {},
	"Connection":          {},
}

// GetProxyConn connect proxy
// ref: http/transport.go dialConn func
func GetProxyConn(ctx context.Context, proxyUrl *url.URL, address string, opts ProxyConnOptions) (net.Conn, error) {
	var conn net.Conn
	// socks5 and socks5h share the SOCKS5 branch: x/net/proxy's SOCKS5
	// dialer always sends the target as a domain name when it is one (ATYP
	// 0x03), i.e. resolution happens at the proxy — the socks5h semantics.
	// Matching on both schemes keeps a socks5h upstream from falling into
	// the HTTP-CONNECT branch, where the handshake would fail.
	if proxyUrl.Scheme == "socks5" || proxyUrl.Scheme == "socks5h" {
		//检测socks5认证信息
		proxyAuth := &proxy.Auth{}
		if proxyUrl.User != nil {
			user := proxyUrl.User.Username()
			pass, _ := proxyUrl.User.Password()
			proxyAuth.User = user
			proxyAuth.Password = pass
		}
		dialer, err := proxy.SOCKS5("tcp", proxyUrl.Host, proxyAuth, proxy.Direct)
		if err != nil {
			return nil, err
		}
		dc := dialer.(interface {
			DialContext(ctx context.Context, network, addr string) (net.Conn, error)
		})
		conn, err = dc.DialContext(ctx, "tcp", address)
		if err != nil {
			conn.Close()
			return nil, err
		}
		return conn, err
	} else {
		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", proxyUrl.Host)
		if err != nil {
			return nil, err
		}
		// 如果代理URL是HTTPS，则进行TLS握手
		if proxyUrl.Scheme == "https" {
			tlsConfig := &tls.Config{
				ServerName:         proxyUrl.Hostname(), // 设置TLS握手的服务器名称
				InsecureSkipVerify: opts.SSLInsecure,
				// 可以在这里添加其他TLS配置
			}
			// 包装原始连接为TLS连接
			tlsConn := tls.Client(conn, tlsConfig)
			// 执行TLS握手
			if err := tlsConn.HandshakeContext(ctx); err != nil {
				conn.Close() // 握手失败，关闭连接
				return nil, err
			}
			conn = tlsConn // 使用TLS连接替换原始连接
		}
		connectReq := &http.Request{
			Method: "CONNECT",
			URL:    &url.URL{Opaque: address},
			Host:   address,
			Header: http.Header{},
		}
		if proxyUrl.User != nil {
			connectReq.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(proxyUrl.User.String())))
		}
		for key, vals := range opts.ExtraHeaders {
			if _, reserved := reservedConnectHeaders[http.CanonicalHeaderKey(key)]; reserved {
				continue
			}
			for _, v := range vals {
				connectReq.Header.Add(key, v)
			}
		}
		connectCtx, cancel := context.WithTimeout(ctx, 1*time.Minute)
		defer cancel()
		didReadResponse := make(chan struct{}) // closed after CONNECT write+read is done or fails
		var resp *http.Response
		// Write the CONNECT request & read the response.
		go func() {
			defer close(didReadResponse)
			err = connectReq.Write(conn)
			if err != nil {
				return
			}
			// Okay to use and discard buffered reader here, because
			// TLS server will not speak until spoken to.
			br := bufio.NewReader(conn)
			resp, err = http.ReadResponse(br, connectReq)
		}()
		select {
		case <-connectCtx.Done():
			conn.Close()
			<-didReadResponse
			return nil, connectCtx.Err()
		case <-didReadResponse:
			// resp or err now set
		}
		if err != nil {
			conn.Close()
			return nil, err
		}
		if resp.StatusCode != 200 {
			_, text, ok := strings.Cut(resp.Status, " ")
			conn.Close()
			if !ok {
				return nil, errors.New("unknown status code")
			}
			return nil, errors.New(text)
		}
		// The reply headers are the only place an upstream proxy can tell us
		// which route it picked, so hand them back before returning the tunnel.
		if opts.ResponseHeaders != nil {
			for key, vals := range resp.Header {
				opts.ResponseHeaders[key] = append([]string(nil), vals...)
			}
		}
		return conn, nil
	}
}
