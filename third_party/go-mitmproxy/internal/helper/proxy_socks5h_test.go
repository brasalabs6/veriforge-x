package helper

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/url"
	"testing"
	"time"
)

// startFakeSocks5 accepts one SOCKS5 handshake and reports the address type the
// client asked for on the CONNECT. It answers with a success reply and then
// holds the connection open so GetProxyConn returns it.
func startFakeSocks5(t *testing.T, wantATYP byte) (addr string, gotATYP chan byte) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	gotATYP = make(chan byte, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		// greeting: VER, NMETHODS, METHODS
		hdr := make([]byte, 2)
		if _, err := io.ReadFull(conn, hdr); err != nil {
			return
		}
		methods := make([]byte, hdr[1])
		if _, err := io.ReadFull(conn, methods); err != nil {
			return
		}
		if _, err := conn.Write([]byte{0x05, 0x00}); err != nil { // no auth
			return
		}
		// request: VER, CMD, RSV, ATYP
		req := make([]byte, 4)
		if _, err := io.ReadFull(conn, req); err != nil {
			return
		}
		gotATYP <- req[3]
		switch req[3] {
		case 0x01: // IPv4
			_, _ = io.ReadFull(conn, make([]byte, 4))
		case 0x03: // domain
			l := make([]byte, 1)
			if _, err := io.ReadFull(conn, l); err != nil {
				return
			}
			_, _ = io.ReadFull(conn, make([]byte, int(l[0])))
		case 0x04: // IPv6
			_, _ = io.ReadFull(conn, make([]byte, 16))
		}
		_, _ = io.ReadFull(conn, make([]byte, 2)) // port
		// success reply with a dummy bound address
		reply := []byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0}
		if _, err := conn.Write(reply); err != nil {
			return
		}
		time.Sleep(2 * time.Second) // keep the tunnel open for the caller
	}()
	return ln.Addr().String(), gotATYP
}

// TestGetProxyConnSocks5hResolvesAtProxy — F9: the MITM's upstream dialer only
// recognised the literal scheme "socks5", so a socks5h:// global proxy fell into
// the HTTP-CONNECT branch and the handshake failed (capture-on egress broke).
// socks5h must take the SOCKS5 branch, and the hostname must be sent to the
// proxy as a DOMAIN (ATYP 0x03) so the exit resolves it — never resolved here.
func TestGetProxyConnSocks5hResolvesAtProxy(t *testing.T) {
	addr, gotATYP := startFakeSocks5(t, 0x03)
	u, err := url.Parse("socks5h://" + addr)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := GetProxyConn(context.Background(), u, "example.com:443", ProxyConnOptions{})
	if err != nil {
		t.Fatalf("GetProxyConn(socks5h): %v", err)
	}
	defer conn.Close()
	select {
	case atyp := <-gotATYP:
		if atyp != 0x03 {
			t.Fatalf("ATYP = %#x, want 0x03 (domain, resolved at the proxy)", atyp)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("proxy never received a SOCKS5 request")
	}
}

// TestGetProxyConnSocks5StillWorks pins the plain scheme after the change.
func TestGetProxyConnSocks5StillWorks(t *testing.T) {
	addr, gotATYP := startFakeSocks5(t, 0x03)
	u, err := url.Parse("socks5://" + addr)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := GetProxyConn(context.Background(), u, "example.com:443", ProxyConnOptions{})
	if err != nil {
		t.Fatalf("GetProxyConn(socks5): %v", err)
	}
	defer conn.Close()
	select {
	case <-gotATYP:
	case <-time.After(3 * time.Second):
		t.Fatal("proxy never received a SOCKS5 request")
	}
}

// TestCanonicalAddrSocks5h keeps a socks5h proxy URL without an explicit port
// from losing its default (1080) — the dialer would otherwise connect to "".
func TestCanonicalAddrSocks5h(t *testing.T) {
	u, err := url.Parse("socks5h://proxy.internal")
	if err != nil {
		t.Fatal(err)
	}
	if got := CanonicalAddr(u); got != "proxy.internal:1080" {
		t.Fatalf("CanonicalAddr = %q, want proxy.internal:1080", got)
	}
}

// keep binary imported for the reply framing above if it changes.
var _ = binary.BigEndian
