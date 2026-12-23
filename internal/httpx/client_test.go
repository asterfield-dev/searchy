package httpx

import (
	"context"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// serve starts an HTTP/2 server and returns a client from New that trusts it.
func serve(t *testing.T, idle time.Duration, handler http.HandlerFunc) (string, *http.Client, *http.Transport) {
	t.Helper()
	server := httptest.NewUnstartedServer(handler)
	server.EnableHTTP2 = true
	server.Config.IdleTimeout = idle
	server.StartTLS()
	t.Cleanup(server.Close)
	client := New()
	transport := client.Transport.(*http.Transport)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	transport.TLSClientConfig.RootCAs = roots
	t.Cleanup(transport.CloseIdleConnections)
	return server.URL, client, transport
}

func get(t *testing.T, client *http.Client, url string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil || resp.ProtoMajor != 2 {
		t.Fatalf("proto=%s err=%v", resp.Proto, err)
	}
}

func TestNewConnectionResumesItsTLSSession(t *testing.T) {
	var resumed atomic.Int32
	url, client, transport := serve(t, 0, func(w http.ResponseWriter, r *http.Request) {
		if r.TLS.DidResume {
			resumed.Add(1)
		}
		_, _ = io.WriteString(w, "ok")
	})
	get(t, client, url)
	transport.CloseIdleConnections()
	get(t, client, url)
	if resumed.Load() != 1 {
		t.Fatal("second connection made a full handshake")
	}
}

func TestRequestAfterServerClosedAnIdleConnection(t *testing.T) {
	var last atomic.Value
	url, client, _ := serve(t, 50*time.Millisecond, func(_ http.ResponseWriter, r *http.Request) { last.Store(r.RemoteAddr) })
	get(t, client, url)
	first := last.Load()
	time.Sleep(300 * time.Millisecond)
	get(t, client, url)
	if last.Load() == first {
		t.Fatal("the server never closed the first connection")
	}
}

// mute is a connection that can go silent the way a dropped NAT entry does:
// writes vanish, nothing arrives and no error is reported.
type mute struct {
	net.Conn
	silent *atomic.Bool
}

func (m mute) Write(p []byte) (int, error) {
	if m.silent.Load() {
		return len(p), nil
	}
	return m.Conn.Write(p)
}

func TestPingRetiresASilentlyDeadConnection(t *testing.T) {
	url, client, transport := serve(t, 0, func(http.ResponseWriter, *http.Request) {})
	if c := transport.HTTP2; c == nil || c.SendPingTimeout <= 0 || c.SendPingTimeout >= transport.IdleConnTimeout {
		t.Fatalf("idle connections are not checked: %+v", c)
	}
	transport.HTTP2.SendPingTimeout, transport.HTTP2.PingTimeout = 100*time.Millisecond, 100*time.Millisecond
	dial, silent, dials := transport.DialContext, new(atomic.Bool), 0
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		dials++
		if dials == 1 && err == nil {
			conn = mute{conn, silent}
		}
		return conn, err
	}
	get(t, client, url)
	silent.Store(true)
	time.Sleep(600 * time.Millisecond)
	get(t, client, url)
	if dials != 2 {
		t.Fatalf("dials=%d", dials)
	}
}
