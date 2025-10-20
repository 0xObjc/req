package req

import (
    "context"
    "crypto/tls"
    "io"
    "net"
    "net/http"
    "net/http/httptest"
    "net/http/httptrace"
    "net/url"
    "testing"
)

func newProxy(t *testing.T) *httptest.Server {
    h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        if r.Method == http.MethodConnect {
            // Dial the target host
            dstConn, err := net.Dial("tcp", r.Host)
            if err != nil {
                http.Error(w, err.Error(), http.StatusBadGateway)
                return
            }
            hj, ok := w.(http.Hijacker)
            if !ok {
                http.Error(w, "proxy does not support hijacking", http.StatusInternalServerError)
                _ = dstConn.Close()
                return
            }
            clientConn, buf, err := hj.Hijack()
            if err != nil {
                _ = dstConn.Close()
                return
            }
            // Send 200 OK to establish the tunnel
            _, _ = io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n")
            // Flush any buffered data
            if buf != nil {
                _ = buf.Writer.Flush()
            }
            // Bidirectional copy
            go func() { _, _ = io.Copy(dstConn, clientConn) }()
            _, _ = io.Copy(clientConn, dstConn)
            _ = clientConn.Close()
            _ = dstConn.Close()
            return
        }
        http.Error(w, "proxy only supports CONNECT in tests", http.StatusMethodNotAllowed)
    })
    return httptest.NewServer(h)
}

func captureConnEvents(ctx context.Context) (context.Context, *httptrace.GotConnInfo, *int32, *int32) {
    var connects int32
    var handshakes int32
    var got httptrace.GotConnInfo
    trace := &httptrace.ClientTrace{
        ConnectStart:       func(network, addr string) { connects++ },
        TLSHandshakeStart:  func() { handshakes++ },
        GotConn:            func(info httptrace.GotConnInfo) { got = info },
    }
    return httptrace.WithClientTrace(ctx, trace), &got, &connects, &handshakes
}

func TestPreconnectHTTP1Direct(t *testing.T) {
    // HTTP/1.1 server
    ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        w.WriteHeader(200)
        w.Write([]byte("ok"))
    }))
    defer ts.Close()

    c := C()
    ctx, got, _, handshakes := captureConnEvents(context.Background())
    // Preconnect for H1
    if err := c.Preconnect(context.Background(), ts.URL, PreconnectOptions{Protocol: ProtocolH1, Conns: 1}); err != nil {
        t.Fatalf("preconnect failed: %v", err)
    }

    resp := c.Get(ts.URL).Do(ctx)
    if resp.Err != nil {
        t.Fatalf("request error: %v", resp.Err)
    }
    if resp.StatusCode != 200 {
        t.Fatalf("unexpected status: %d", resp.StatusCode)
    }
    // For HTTP/1, preconnected connection should be marked reused & idle
    if !got.Reused || !got.WasIdle {
        t.Fatalf("expected reused idle connection for preconnect (got reused=%v idle=%v)", got.Reused, got.WasIdle)
    }
    if *handshakes != 0 {
        // HTTP target does not perform TLS handshake
        t.Fatalf("expected 0 TLSHandshakeStart on http, got %d", *handshakes)
    }

    // Fallback when pool empty (new client, no preconnect): expect non-reused
    c2 := C()
    ctx2, got2, _, _ := captureConnEvents(context.Background())
    resp2 := c2.Get(ts.URL).Do(ctx2)
    if resp2.Err != nil {
        t.Fatalf("request error: %v", resp2.Err)
    }
    if resp2.StatusCode != 200 {
        t.Fatalf("unexpected status: %d", resp2.StatusCode)
    }
    if got2.Reused {
        t.Fatalf("expected non-reused connection without preconnect")
    }
}

func newH2TLSServer(t *testing.T) *httptest.Server {
    hs := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        w.WriteHeader(200)
        w.Write([]byte("ok"))
    }))
    hs.EnableHTTP2 = true
    hs.StartTLS()
    return hs
}

func TestPreconnectHTTP2Direct(t *testing.T) {
    hs := newH2TLSServer(t)
    defer hs.Close()

    c := C()
    c.EnableInsecureSkipVerify()
    ctx, _, _, handshakes := captureConnEvents(context.Background())
    // Preconnect preferring H2
    if err := c.Preconnect(context.Background(), hs.URL, PreconnectOptions{Protocol: ProtocolH2, Conns: 1}); err != nil {
        t.Fatalf("preconnect h2 failed: %v", err)
    }
    resp := c.Get(hs.URL).Do(ctx)
    if resp.Err != nil {
        t.Fatalf("request error: %v", resp.Err)
    }
    if resp.StatusCode != 200 {
        t.Fatalf("unexpected status: %d", resp.StatusCode)
    }
    // Should not perform a TLS handshake on request path
    if *handshakes != 0 {
        t.Fatalf("expected 0 TLSHandshakeStart on preconnected h2 request, got %d", *handshakes)
    }

    // Fallback comparison
    c2 := C()
    c2.EnableInsecureSkipVerify()
    ctx2, _, _, handshakes2 := captureConnEvents(context.Background())
    resp2 := c2.Get(hs.URL).Do(ctx2)
    if resp2.Err != nil {
        t.Fatalf("request error: %v", resp2.Err)
    }
    if resp2.StatusCode != 200 {
        t.Fatalf("unexpected status: %d", resp2.StatusCode)
    }
    if *handshakes2 == 0 {
        t.Fatalf("expected at least 1 TLSHandshakeStart without preconnect (h2)")
    }
}

func newTLSNoH2Server(t *testing.T) *httptest.Server {
    hs := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        w.WriteHeader(200)
        w.Write([]byte("ok"))
    }))
    // Disable HTTP/2 by setting TLSNextProto per net/http docs
    hs.Config.TLSNextProto = make(map[string]func(*http.Server, *tls.Conn, http.Handler))
    hs.StartTLS()
    return hs
}

func TestPreconnectProxyCONNECT(t *testing.T) {
    proxy := newProxy(t)
    defer proxy.Close()

    origin := newTLSNoH2Server(t)
    defer origin.Close()

    c := C()
    c.EnableInsecureSkipVerify()
    // Configure HTTP proxy
    pu, _ := url.Parse(proxy.URL)
    c.Transport.SetProxy(http.ProxyURL(pu))

    ctx, got, _, handshakes := captureConnEvents(context.Background())

    // Prebuild CONNECT tunnel and TLS handshake to origin
    if err := c.Preconnect(context.Background(), origin.URL, PreconnectOptions{Protocol: ProtocolAuto, Conns: 1, UseProxyTunnel: true}); err != nil {
        t.Fatalf("preconnect via proxy failed: %v", err)
    }

    resp := c.Get(origin.URL).Do(ctx)
    if resp.Err != nil {
        t.Fatalf("request error: %v", resp.Err)
    }
    if resp.StatusCode != 200 {
        t.Fatalf("unexpected status: %d", resp.StatusCode)
    }
    // No new handshakes expected on the request path and reused connection
    if *handshakes != 0 {
        t.Fatalf("expected 0 TLSHandshakeStart with proxy preconnect, got %d", *handshakes)
    }
    if !got.Reused {
        t.Fatalf("expected reused connection over proxy preconnect")
    }

    // Control: new client without preconnect, expect handshake
    c2 := C()
    c2.EnableInsecureSkipVerify()
    c2.Transport.SetProxy(http.ProxyURL(pu))
    ctx2, _, _, handshakes2 := captureConnEvents(context.Background())
    resp2 := c2.Get(origin.URL).Do(ctx2)
    if resp2.Err != nil {
        t.Fatalf("request error: %v", resp2.Err)
    }
    if resp2.StatusCode != 200 {
        t.Fatalf("unexpected status: %d", resp2.StatusCode)
    }
    if *handshakes2 == 0 {
        t.Fatalf("expected at least 1 TLSHandshakeStart without proxy preconnect")
    }
}
