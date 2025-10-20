package req

import (
    "context"
    "errors"
    "net/http"
    urlpkg "net/url"
    "strings"
    "time"
)

// ProtocolMode declares the preconnect target protocol preference.
// auto: follow ALPN and server capabilities (default)
// h1: force HTTP/1.1 TCP+TLS (disable ALPN h2 offering)
// h2: prefer HTTP/2 over TLS (falls back to HTTP/1.1 if server doesn't support h2)
type ProtocolMode string

const (
    ProtocolAuto ProtocolMode = "auto"
    ProtocolH1   ProtocolMode = "h1"
    ProtocolH2   ProtocolMode = "h2"
)

// PreconnectOptions controls the behavior of Client.Preconnect.
// Conns: number of TCP connections to pre-establish. For HTTP/2, a single TCP conn is sufficient.
// Protocol: preferred protocol (auto by default). H3/QUIC preconnect is not supported in V1.
// IdleTTL: optional TTL for preconnected idle conns. Defaults to Transport.IdleConnTimeout.
// UseProxyTunnel: when true and an HTTP proxy is configured, for https targets prebuild a CONNECT tunnel.
// When false and target is http with HTTP proxy, pre-opens proxy TCP without CONNECT.
type PreconnectOptions struct {
    Conns          int
    Protocol       ProtocolMode
    IdleTTL        time.Duration
    UseProxyTunnel bool
}

// Preconnect proactively establishes TCP and TLS (with ALPN) connections to the target and
// places them into the Transport's idle pool for immediate reuse by the first request.
// target can be a full URL (scheme://host[:port]) or host[:port]. If scheme is omitted,
// https is assumed.
func (c *Client) Preconnect(ctx context.Context, target string, opts PreconnectOptions) error {
    if c == nil || c.Transport == nil {
        return errors.New("req: client has no transport")
    }
    // Defaults
    if opts.Protocol == "" {
        opts.Protocol = ProtocolAuto
    }
    // Determine default conn count
    num := opts.Conns
    if num <= 0 {
        if opts.Protocol == ProtocolH1 {
            num = 2
        } else {
            // For auto/h2, one TCP connection is generally sufficient
            num = 1
        }
    }

    u, err := parsePreconnectTarget(target)
    if err != nil {
        return err
    }

    // Build a synthetic request used solely for dialing decisions (proxy, SNI, etc).
    req := &http.Request{Method: http.MethodGet, URL: u, Header: make(http.Header)}
    // Force-only-H1 for HTTPS by mimicking an Upgrade request so requestRequiresHTTP1 returns true.
    if opts.Protocol == ProtocolH1 && strings.EqualFold(u.Scheme, "https") {
        req.Header.Set("Connection", "upgrade")
        req.Header.Set("Upgrade", "websocket")
    }
    if ctx != nil {
        req = req.WithContext(ctx)
    }

    // Compute connect method using the existing transport logic.
    t := c.Transport
    // Use the same path as RoundTrip to construct connect method
    treq := &transportRequest{Request: req, ctx: req.Context()}
    cm, err := t.connectMethodForRequest(treq)
    if err != nil {
        return err
    }

    // If HTTPS via HTTP proxy and UseProxyTunnel is false, skip tunneling preconnect.
    if u.Scheme == "https" && cm.proxyURL != nil {
        ps := cm.proxyURL.Scheme
        if (ps == "http" || ps == "https") && !opts.UseProxyTunnel {
            // Not beneficial to pre-open a plain proxy conn for an HTTPS origin (key mismatch), skip.
            return nil
        }
    }

    // For HTTP/2, a single connection is typically enough. If caller insisted on more,
    // we'll still loop but the http2 pool may decide not to use extras.
    for i := 0; i < num; i++ {
        if err := c.preconnectOnce(ctx, treq, cm, opts); err != nil {
            return err
        }
    }
    return nil
}

func (c *Client) preconnectOnce(ctx context.Context, treq *transportRequest, cm connectMethod, opts PreconnectOptions) error {
    // Recreate the request and transport request per attempt to avoid races if context changes.
    req := treq.Request.Clone(treq.Request.Context())
    wtreq := &transportRequest{Request: req, ctx: req.Context()}
    pc, err := c.Transport.getConn(wtreq, cm)
    if err != nil {
        return err
    }
    // If HTTP/2 alt connection, dialConn path has already registered it with http2 pool
    // and put it into the shared idle set. Nothing else to do.
    if pc.alt != nil {
        return nil
    }
    // Put HTTP/1 connection into idle pool.
    c.Transport.putOrCloseIdleConn(pc)
    // Override idle TTL if requested (HTTP/1 only).
    if opts.IdleTTL > 0 {
        pc.t.idleMu.Lock()
        if pc.idleTimer != nil {
            pc.idleTimer.Reset(opts.IdleTTL)
        } else {
            pc.idleTimer = time.AfterFunc(opts.IdleTTL, pc.closeConnIfStillIdle)
        }
        pc.idleAt = time.Now()
        pc.t.idleMu.Unlock()
    }
    return nil
}

func parsePreconnectTarget(target string) (*urlpkg.URL, error) {
    if strings.Contains(target, "://") {
        u, err := urlpkg.Parse(target)
        if err != nil {
            return nil, err
        }
        return u, nil
    }
    // host or host:port
    // Default to https if scheme missing.
    return urlpkg.Parse("https://" + target)
}

// WithPreconnectTargets asynchronously preheats connections to the given targets
// using the provided options. It returns the client for chaining.
func (c *Client) WithPreconnectTargets(targets []string, opts PreconnectOptions) *Client {
    if len(targets) == 0 {
        return c
    }
    go func() {
        ctx := context.Background()
        for _, t := range targets {
            _ = c.Preconnect(ctx, t, opts)
        }
    }()
    return c
}
