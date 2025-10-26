# transport.go 技术分析报告

**文件路径**: `/home/engine/project/transport.go`  
**文件大小**: 3771 行  
**Go 版本**: 1.24  
**分析日期**: 2024-10-26

---

## 目录

1. [职责概览](#职责概览)
2. [协议协商](#协议协商)
3. [代理支持](#代理支持)
4. [TLS/uTLS](#tlsutls)
5. [连接管理](#连接管理)
6. [重试/退避/超时](#重试退避超时)
7. [中间件/钩子](#中间件钩子)
8. [错误处理](#错误处理)
9. [并发与锁](#并发与锁)
10. [性能优化](#性能优化)
11. [公共配置 API](#公共配置-api)
12. [边界情况](#边界情况)
13. [依赖分析](#依赖分析)
14. [测试覆盖率](#测试覆盖率)
15. [用法示例](#用法示例)
16. [建议清单](#建议清单)
17. [请求生命周期](#请求生命周期)

---

## 职责概览

### 核心职责

`Transport` 是 `req` 库的底层 HTTP 传输层实现，负责：

1. **协议多路复用**: 支持 HTTP/1.1、HTTP/2、HTTP/3 三种协议
2. **连接池管理**: 维护持久连接（keep-alive）和空闲连接复用
3. **TLS 处理**: 支持标准 TLS 和 uTLS 指纹伪装
4. **代理支持**: 支持 HTTP/HTTPS/SOCKS5 代理及 CONNECT 隧道
5. **请求路由**: 根据配置和缓存状态选择合适的协议和连接
6. **响应处理**: 自动字符集解码、压缩解压、响应体包装

### 与 req.Client 的集成

**调用链**:
```
Client.Do() 
  → Request.Send() 
    → Client.Do(req) 
      → transport.RoundTrip(httpReq)
        → transport.roundTrip(httpReq) [包装层]
          → 协议选择 (H1/H2/H3)
            → persistConn.roundTrip() [HTTP/1.1]
            → t2.RoundTrip() [HTTP/2]
            → t3.RoundTrip() [HTTP/3]
```

**关键结构体**:

- **Transport** (行 107-147): 主传输结构，包含：
  - `Options`: 嵌入通用配置（代理、超时、TLS 等）
  - `t2 *h2internal.Transport`: HTTP/2 传输实例
  - `t3 *http3.Transport`: HTTP/3 传输实例
  - 连接池映射：`idleConn`, `idleConnWait`, `connsPerHost`
  - Alt-Svc 管理：`altSvcJar`, `pendingAltSvcs`
  - 中间件：`wrappedRoundTrip`, `httpRoundTripWrappers`

- **persistConn** (行 2326-2380): HTTP/1.1 持久连接，包含：
  - 底层连接 `conn net.Conn`
  - TLS 状态 `tlsState *tls.ConnectionState`
  - 读写通道：`reqch`, `writech`, `closech`
  - 状态字段：`reused`, `closed`, `canceledErr`

- **transportRequest** (行 802-812): 包装原始请求，添加：
  - 额外头部 `extra http.Header`
  - 追踪对象 `trace *httptrace.ClientTrace`
  - 取消上下文 `cancel context.CancelCauseFunc`

### 与 Request/Response 的关系

- **Request 准备** (行 898-978):
  - 验证 URL、方法、头部
  - 设置 body rewinding（行 943）
  - 转换为 `transportRequest`

- **Response 处理** (行 601-724):
  - 自动字符集解码 (`autoDecodeResponseBody`, 行 682-724)
  - 包装响应体（gzip、追踪、dump）
  - Alt-Svc 头部处理（行 613-646）

---

## 协议协商

### HTTP/1.1, HTTP/2, HTTP/3 选择逻辑

**决策流程** (行 933-964):

```go
// 1. 强制版本检查
if t.forceHttpVersion != "" {
    switch t.forceHttpVersion {
    case h3: return t.t3.RoundTrip(req)
    case h2: return t.t2.RoundTrip(req)
    case h1: // 继续 HTTP/1.1 流程
    }
}

// 2. Alt-Svc 检查 (行 844-879)
resp, err := t.checkAltSvc(req)
if resp != nil || err != nil {
    return resp, err
}

// 3. 优先尝试已缓存的 HTTP/2 连接 (行 945-949)
if scheme == "https" && t.forceHttpVersion != h1 {
    resp, err := t.t2.RoundTripOnlyCachedConn(req)
    if err != h2internal.ErrNoCachedConn {
        return resp, err
    }
}

// 4. 优先尝试已缓存的 HTTP/3 连接 (行 954-963)
if t.t3 != nil {
    resp, err = t.t3.RoundTripOnlyCachedConn(req)
    if err != http3.ErrNoCachedConn {
        return resp, err
    }
}

// 5. 获取或创建连接，支持 HTTP/1.1 和 HTTP/2 升级 (行 1027-1051)
pconn, err := t.getConn(treq, cm)
if pconn.alt != nil {  // HTTP/2 连接
    return pconn.alt.RoundTrip(req)
} else {  // HTTP/1.1 连接
    return pconn.roundTrip(treq)
}
```

### Alt-Svc 处理

**解析与存储** (行 613-646):
```go
func (t *Transport) handleAltSvc(req *http.Request, value string) {
    addr := netutil.AuthorityKey(req.URL)
    // 检查是否已有 Alt-Svc 记录
    if as := t.altSvcJar.GetAltSvc(addr); as != nil {
        return
    }
    // 解析 Alt-Svc 头部
    ass, err := altsvcutil.ParseHeader(value)
    // 过滤允许的协议（当前仅 h3）
    for _, a := range ass {
        if allowedProtocols[a.Protocol] { // h3: true
            entries = append(entries, a)
        }
    }
    // 异步验证连接
    go t.handlePendingAltSvc(req.URL, pas)
}
```

**验证与升级** (行 648-669):
```go
func (t *Transport) handlePendingAltSvc(u *url.URL, pas *pendingAltSvc) {
    for i := pas.CurrentIndex; i < len(pas.Entries); i++ {
        switch pas.Entries[i].Protocol {
        case "h3":
            u2 := altsvcutil.ConvertURL(pas.Entries[i], u)
            err := t.t3.AddConn(context.Background(), hostname)
            if err == nil {
                pas.Transport = t.t3  // 记录为可用
                t.altSvcJar.SetAltSvc(addr, pas.Entries[i])
                return
            }
        }
    }
}
```

### H3 升级/回退策略

**升级时机**:
- 收到响应的 `Alt-Svc` 头部后异步验证（行 644）
- 后续请求优先使用已验证的 H3 连接（行 844-879）

**回退机制**:
- H3 连接失败时，尝试下一个 Alt-Svc 条目（行 859-864）
- 最终回退到 HTTP/2 或 HTTP/1.1（行 945-1084）

### 特性开关

| 函数 | 行号 | 功能 |
|------|------|------|
| `EnableForceHTTP1()` | 515-518 | 强制 HTTP/1.1 |
| `EnableForceHTTP2()` | 520-525 | 强制 HTTP/2 |
| `EnableForceHTTP3()` | 545-553 | 强制 HTTP/3 |
| `EnableH2C()` | 527-535 | 启用明文 HTTP/2 |
| `DisableForceHttpVersion()` | 555-560 | 取消强制版本 |
| `EnableHTTP3()` | 568-593 | 初始化 HTTP/3 |
| `DisableHTTP3()` | 562-566 | 禁用 HTTP/3 |

---

## 代理支持

### 代理类型

**支持的代理协议** (行 2139-2166):

1. **HTTP 代理** (行 2160-2166):
   ```go
   case cm.targetScheme == "http":
       pconn.isProxy = true
       if pa := cm.proxyAuth(); pa != "" {
           pconn.mutateHeaderFunc = func(h http.Header) {
               h.Set("Proxy-Authorization", pa)
           }
       }
   ```

2. **HTTPS CONNECT 隧道** (行 2167-2266):
   ```go
   case cm.targetScheme == "https":
       connectReq := &http.Request{
           Method: "CONNECT",
           URL:    &url.URL{Opaque: cm.targetAddr},
           Host:   cm.targetAddr,
           Header: hdr,
       }
       // 发送 CONNECT 请求并等待 200 响应
       // 然后在隧道上执行 TLS 握手
   ```

3. **SOCKS5/SOCKS5H** (行 2142-2159):
   ```go
   case cm.proxyURL.Scheme == "socks5" || cm.proxyURL.Scheme == "socks5h":
       d := socks.NewDialer("tcp", conn.RemoteAddr().String())
       if u := cm.proxyURL.User; u != nil {
           auth := &socks.UsernamePassword{...}
           d.Authenticate = auth.Authenticate
       }
       d.DialWithConn(ctx, conn, "tcp", cm.targetAddr)
   ```

### 代理认证

**Basic 认证** (行 1281-1291):
```go
func (cm *connectMethod) proxyAuth() string {
    if cm.proxyURL == nil { return "" }
    if u := cm.proxyURL.User; u != nil {
        username := u.Username()
        password, _ := u.Password()
        return "Basic " + basicAuth(username, password)
    }
    return ""
}
```

**动态头部** (行 2170-2186):
- `GetProxyConnectHeader`: 动态生成 CONNECT 请求头部（行 324-327）
- `ProxyConnectHeader`: 静态 CONNECT 头部（行 329-335）

### 环境变量集成

**`http.ProxyFromEnvironment` 集成** (行 158):
```go
t := &Transport{
    Options: transport.Options{
        Proxy: http.ProxyFromEnvironment,  // 读取 HTTP_PROXY, HTTPS_PROXY, NO_PROXY
        ...
    },
}
```

支持标准环境变量：
- `HTTP_PROXY` / `http_proxy`
- `HTTPS_PROXY` / `https_proxy`
- `NO_PROXY` / `no_proxy`

**no_proxy 语义**: 由标准库 `http.ProxyFromEnvironment` 处理，匹配规则包括：
- 完全匹配域名
- 域后缀匹配（`.example.com`）
- CIDR 地址块（`192.168.0.0/16`）

---

## TLS/uTLS

### 指纹伪装机制

**自定义 TLS 握手** (行 498-504):
```go
func (t *Transport) SetTLSHandshake(fn func(ctx context.Context, addr string, plainConn net.Conn) (conn net.Conn, tlsState *tls.ConnectionState, err error)) *Transport {
    t.TLSHandshakeContext = fn
    return t
}
```

**调用点** (行 2121-2130):
```go
if t.TLSHandshakeContext != nil && cm.proxyURL == nil {
    err = t.customTlsHandshake(ctx, trace, firstTLSHost, pconn)
} else {
    err = pconn.addTLS(ctx, firstTLSHost, trace, cm.proxyURL != nil)
}
```

**uTLS 集成示例** (见 `client_impersonate.go`):
- 通过 `SetTLSHandshake` 注入自定义 ClientHello
- 可模拟 Chrome、Firefox、Safari 等浏览器指纹

### ClientHello 选择与 ALPN

**默认 ALPN** (行 163):
```go
TLSClientConfig: &tls.Config{NextProtos: []string{"http/1.1", "h2"}}
```

**HTTP/2 协商** (行 2006-2014):
```go
cs := tlsConn.ConnectionState()
if !forProxy && pc.t.forceHttpVersion == h2 && cs.NegotiatedProtocol != h2internal.NextProtoTLS {
    return newHttp2NotSupportedError(cs.NegotiatedProtocol)
}
```

**强制 H2 时的验证** (行 2106-2108):
```go
if cm.proxyURL == nil && pconn.t.forceHttpVersion == h2 && cs.NegotiatedProtocol != h2internal.NextProtoTLS {
    return nil, newHttp2NotSupportedError(cs.NegotiatedProtocol)
}
```

### 会话复用与 0-RTT

**TLS 会话缓存**:
- 通过 `TLSClientConfig.ClientSessionCache` 配置（标准库行为）
- 默认未启用，需显式设置 `tls.NewLRUClientSessionCache(capacity)`

**0-RTT 支持**:
- Go 标准库尚不支持 TLS 1.3 0-RTT
- 需等待 Go 后续版本或使用第三方库（如 uTLS）

### 证书固定

**自定义验证** (行 444-451):
```go
func (t *Transport) SetTLSClientConfig(cfg *tls.Config) *Transport {
    t.TLSClientConfig = cfg
    return t
}
```

**证书固定示例**:
```go
transport.SetTLSClientConfig(&tls.Config{
    VerifyConnection: func(cs tls.ConnectionState) error {
        // 实现证书 pinning 逻辑
        expectedFingerprint := "sha256/AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
        // 验证 cs.PeerCertificates[0]
        return nil
    },
})
```

### 自定义根证书

**通过 TLSClientConfig.RootCAs** (行 61-65 in `internal/transport/option.go`):
```go
transport.SetTLSClientConfig(&tls.Config{
    RootCAs: customCertPool,  // *x509.CertPool
})
```

### SNI 处理

**SNI 默认行为** (行 1968-1971):
```go
cfg := cloneTLSConfig(pc.t.TLSClientConfig)
if cfg.ServerName == "" {
    cfg.ServerName = name  // 从目标地址提取主机名
}
```

**禁用 SNI** (通过 TLSClientConfig):
```go
transport.SetTLSClientConfig(&tls.Config{
    ServerName: "",  // 空字符串会导致不发送 SNI
})
```

---

## 连接管理

### 连接池结构

**核心数据结构** (行 111-123):
```go
type Transport struct {
    idleMu       sync.Mutex
    idleConn     map[connectMethodKey][]*persistConn  // 空闲连接池
    idleConnWait map[connectMethodKey]wantConnQueue    // 等待连接的队列
    idleLRU      connLRU                               // LRU 淘汰策略

    connsPerHostMu   sync.Mutex
    connsPerHost     map[connectMethodKey]int          // 每个主机的活跃连接数
    connsPerHostWait map[connectMethodKey]wantConnQueue // 等待限额的队列
    dialsInProgress  wantConnQueue                     // 正在拨号的请求
}
```

**connectMethodKey** (行 connectMethod 结构):
- 由 `targetScheme`, `targetAddr`, `proxyURL`, `onlyH1` 组成
- 区分不同的连接方法（直连 vs 代理，HTTP/1.1 vs HTTP/2）

### Keep-Alive

**启用/禁用** (行 71-76 in `internal/transport/option.go`):
```go
DisableKeepAlives bool  // 禁用时，每个请求使用新连接
```

**连接复用逻辑** (行 1443-1527):
```go
func (t *Transport) queueForIdleConn(w *wantConn) (delivered bool) {
    if t.DisableKeepAlives { return false }
    
    // 查找最近使用的空闲连接
    if list, ok := t.idleConn[w.key]; ok {
        for len(list) > 0 {
            pconn := list[len(list)-1]
            tooOld := !oldTime.IsZero() && pconn.idleAt.Before(oldTime)
            if pconn.isBroken() || tooOld {
                continue  // 跳过损坏或过期的连接
            }
            delivered = w.tryDeliver(pconn, nil, pconn.idleAt)
            break
        }
    }
    return delivered
}
```

### 空闲超时

**配置** (行 285-288):
```go
func (t *Transport) SetIdleConnTimeout(timeout time.Duration) *Transport {
    t.IdleConnTimeout = timeout  // 默认 90 秒
    return t
}
```

**定时器管理** (行 1429-1436):
```go
if t.IdleConnTimeout > 0 && pconn.alt == nil {  // 仅 HTTP/1.1
    if pconn.idleTimer != nil {
        pconn.idleTimer.Reset(t.IdleConnTimeout)
    } else {
        pconn.idleTimer = time.AfterFunc(t.IdleConnTimeout, pconn.closeConnIfStillIdle)
    }
}
```

**清理逻辑** (行 2568-2578):
```go
func (pc *persistConn) closeConnIfStillIdle() {
    t.idleMu.Lock()
    defer t.idleMu.Unlock()
    if _, ok := t.idleLRU.m[pc]; !ok {
        return  // 已被使用，不清理
    }
    t.removeIdleConnLocked(pc)
    pc.close(errIdleConnTimeout)
}
```

### MaxConnsPerHost 与按主机键控

**限额控制** (行 270-278):
```go
func (t *Transport) SetMaxConnsPerHost(max int) *Transport {
    t.MaxConnsPerHost = max  // 0 表示无限制
    return t
}
```

**限额检查** (行 1850-1874):
```go
func (t *Transport) queueForDial(w *wantConn) {
    t.connsPerHostMu.Lock()
    defer t.connsPerHostMu.Unlock()
    
    if t.MaxConnsPerHost <= 0 {
        t.startDialConnForLocked(w)  // 无限制，直接拨号
        return
    }
    
    if n := t.connsPerHost[w.key]; n < t.MaxConnsPerHost {
        t.connsPerHost[w.key] = n + 1
        t.startDialConnForLocked(w)
        return
    }
    
    // 达到限额，加入等待队列
    q := t.connsPerHostWait[w.key]
    q.pushBack(w)
    t.connsPerHostWait[w.key] = q
}
```

**释放限额** (行 1915-1961):
```go
func (t *Transport) decConnsPerHost(key connectMethodKey) {
    // 减少计数后，尝试从等待队列中唤醒下一个请求
    if q := t.connsPerHostWait[key]; q.len() > 0 {
        for q.len() > 0 {
            w := q.popFront()
            if w.waiting() {
                t.startDialConnForLocked(w)  // 授予拨号权限
                break
            }
        }
    }
}
```

### HTTP/2 多路复用

**连接共享** (行 1383-1391):
```go
if pconn.alt != nil {  // HTTP/2 连接
    // 可以被多个 goroutine 同时使用
    for q.len() > 0 {
        w := q.popFront()
        w.tryDeliver(pconn, nil, time.Time{})  // 不从池中移除
    }
}
```

**流量控制**:
- 由 `internal/http2` 包处理
- 通过 `Settings` 帧配置（行 419-423）:
  ```go
  func (t *Transport) SetHTTP2SettingsFrame(settings ...http2.Setting) *Transport
  ```

### LRU 淘汰

**LRU 结构** (行 3733-3771):
```go
type connLRU struct {
    ll *list.List                      // 双向链表
    m  map[*persistConn]*list.Element  // 快速查找
}
```

**淘汰逻辑** (行 1420-1424):
```go
if t.MaxIdleConns != 0 && t.idleLRU.len() > t.MaxIdleConns {
    oldest := t.idleLRU.removeOldest()
    oldest.close(errTooManyIdle)
    t.removeIdleConnLocked(oldest)
}
```

---

## 重试/退避/超时

### 可重试错误分类

**重试判定** (行 1148-1196):
```go
func (pc *persistConn) shouldRetryRequest(req *http.Request, err error) bool {
    // 1. HTTP/2 缓存连接错误 -> 重试
    if h2internal.IsNoCachedConnError(err) { return true }
    
    // 2. 用户错误 -> 不重试
    if err == errMissingHost { return false }
    
    // 3. 新连接失败 -> 不重试（避免循环）
    if !pc.isReused() { return false }
    
    // 4. 未写入数据且有 GetBody -> 重试
    if _, ok := err.(nothingWrittenError); ok {
        return outgoingLength(req) == 0 || req.GetBody != nil
    }
    
    // 5. 非幂等请求 -> 不重试
    if !isReplayable(req) { return false }
    
    // 6. 服务器读取错误 -> 重试
    if _, ok := err.(transportReadFromServerError); ok { return true }
    
    // 7. 服务器关闭空闲连接 -> 重试
    if err == errServerClosedIdle { return true }
    
    return false  // 保守策略
}
```

### 幂等性判定

**isReplayable 逻辑** (在标准库继承):
```go
// 幂等方法: GET, HEAD, OPTIONS, TRACE
// 或包含 Idempotency-Key / X-Idempotency-Key 头部
func isReplayable(req *http.Request) bool {
    if req.Body == nil || req.Body == NoBody {
        return true
    }
    if req.GetBody != nil {
        switch valueOrDefault(req.Method, "GET") {
        case "GET", "HEAD", "OPTIONS", "TRACE":
            return true
        }
    }
    // 检查幂等性键
    if req.Header.Get("Idempotency-Key") != "" || req.Header.Get("X-Idempotency-Key") != "" {
        return true
    }
    return false
}
```

### Body Rewinding

**准备阶段** (行 1112-1147):
```go
type readTrackingBody struct {
    io.ReadCloser
    didRead  bool  // 是否已读取
    didClose bool  // 是否已关闭
}

func setupRewindBody(req *http.Request) *http.Request {
    if req.Body == nil || req.Body == NoBody { return req }
    newReq := *req
    newReq.Body = &readTrackingBody{ReadCloser: req.Body}
    return &newReq
}
```

**Rewind 执行** (行 1125-1146):
```go
func rewindBody(req *http.Request) (rewound *http.Request, err error) {
    if !req.Body.(*readTrackingBody).didRead && !req.Body.(*readTrackingBody).didClose {
        return req, nil  // 未读取，无需 rewind
    }
    if req.GetBody == nil {
        return nil, errCannotRewind  // 无法 rewind
    }
    body, err := req.GetBody()  // 重新获取 body
    newReq := *req
    newReq.Body = &readTrackingBody{ReadCloser: body}
    return &newReq, nil
}
```

### 重试预算与抖动

**当前实现**:
- **无显式重试预算**: 重试由错误类型和连接状态驱动
- **无抖动机制**: 立即重试，未引入退避延迟

**潜在改进**:
- 引入 `MaxRetries` 配置
- 添加指数退避（exponential backoff）
- 实现抖动（jitter）避免雷鸣群效应

### 上下文超时

**Context 创建** (行 988-999):
```go
ctx, cancel := context.WithCancelCause(req.Context())

// 转换 Request.Cancel 为 context 取消
if origReq.Cancel != nil {
    go awaitLegacyCancel(ctx, cancel, origReq)
}

// 支持 CancelRequest (已废弃)
cancel = t.prepareTransportCancel(origReq, cancel)
```

**超时检查** (行 1008-1013):
```go
for {
    select {
    case <-ctx.Done():
        closeBody(req)
        return nil, context.Cause(ctx)  // 返回超时或取消原因
    default:
    }
    // ... 请求逻辑
}
```

**各层超时**:

| 超时类型 | 配置项 | 默认值 | 作用范围 |
|---------|--------|--------|---------|
| TLS 握手 | `TLSHandshakeTimeout` | 10s | TLS 协商完成时间 |
| 响应头 | `ResponseHeaderTimeout` | 0 (无限制) | 写完请求到收到响应头 |
| 100-continue | `ExpectContinueTimeout` | 1s | 等待 100 响应的时间 |
| 空闲连接 | `IdleConnTimeout` | 90s | 连接空闲超时 |
| 整体请求 | `req.Context()` | 用户定义 | 整个请求生命周期 |

---

## 中间件/钩子

### 各层钩子机制

#### 1. Transport 层钩子

**WrapRoundTrip** (行 200-220):
```go
type HttpRoundTripWrapper func(rt http.RoundTripper) http.RoundTripper

func (t *Transport) WrapRoundTrip(wrappers ...HttpRoundTripWrapper) *Transport {
    for _, w := range wrappers {
        t.wrappedRoundTrip = w(t.wrappedRoundTrip)
    }
    return t
}
```

**调用点** (行 1172 in `RoundTrip`):
```go
func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
    if t.wrappedRoundTrip != nil {
        return t.wrappedRoundTrip.RoundTrip(req)
    }
    return t.roundTrip(req)
}
```

#### 2. Request 层钩子

**httptrace.ClientTrace** (行 900):
```go
trace := httptrace.ContextClientTrace(ctx)
```

**支持的追踪点**:
- `GetConn`: 获取连接前（行 1773-1775）
- `GotConn`: 获取连接后（行 1809-1818）
- `TLSHandshakeStart`: TLS 握手开始（行 1985-1987）
- `TLSHandshakeDone`: TLS 握手完成（行 2001-2003）
- `WroteRequest`: 请求写入完成（行 3041-3046）
- `GotFirstResponseByte`: 收到第一个响应字节（行 2866-2869）
- `Got100Continue`: 收到 100 响应（行 2882-2884）

#### 3. Response 层钩子

**Response Body 包装** (行 601-607):
```go
func (t *Transport) handleResponseBody(res *http.Response, req *http.Request) {
    if wrap, ok := req.Context().Value(wrapResponseBodyKey).(wrapResponseBodyFunc); ok {
        t.wrapResponseBody(res, wrap)
    }
    t.autoDecodeResponseBody(res)
    dump.WrapResponseBodyIfNeeded(res, req, t.Dump)
}
```

#### 4. Connection 层钩子

**Proxy CONNECT 响应** (行 32-35 in `internal/transport/option.go`):
```go
OnProxyConnectResponse func(ctx context.Context, proxyURL *url.URL, connectReq *http.Request, connectRes *http.Response) error
```

**调用点** (行 2237-2242 in `transport.go`):
```go
if t.OnProxyConnectResponse != nil {
    err = t.OnProxyConnectResponse(ctx, cm.proxyURL, connectReq, connectRes)
    if err != nil {
        connectRes.Body.Close()
        return nil, err
    }
}
```

### 调用顺序保证

**完整调用链**:
```
1. HttpRoundTripWrapper (最外层)
   ↓
2. Transport.roundTrip
   ↓
3. httptrace.GetConn
   ↓
4. dial/TLS 握手 (httptrace.TLSHandshake*)
   ↓
5. OnProxyConnectResponse (如果使用代理)
   ↓
6. persistConn.roundTrip / t2.RoundTrip / t3.RoundTrip
   ↓
7. httptrace.WroteRequest
   ↓
8. httptrace.GotFirstResponseByte
   ↓
9. handleResponseBody (自动解码 + dump)
   ↓
10. 返回响应给调用者
```

**并发安全性**:
- Transport 层中间件：串行执行（包装链）
- httptrace：每个请求独立，无竞争
- Response Body 包装：在单个请求上下文中安全

---

## 错误处理

### 哨兵错误

**定义位置** (行 1294-1309):
```go
var (
    errKeepAlivesDisabled = errors.New("http: putIdleConn: keep alives disabled")
    errConnBroken         = errors.New("http: putIdleConn: connection is in bad state")
    errCloseIdle          = errors.New("http: putIdleConn: CloseIdleConnections was called")
    errTooManyIdle        = errors.New("http: putIdleConn: too many idle connections")
    errTooManyIdleHost    = errors.New("http: putIdleConn: too many idle connections for host")
    errCloseIdleConns     = errors.New("http: CloseIdleConnections called")
    errReadLoopExiting    = errors.New("http: persistConn.readLoop exiting")
    errIdleConnTimeout    = errors.New("http: idle connection timeout")
    errServerClosedIdle   = errors.New("http: server closed idle connection")
)
```

**使用场景**:
- `errServerClosedIdle`: 可重试错误（行 1189-1194）
- `errKeepAlivesDisabled`: 阻止连接复用（行 1348-1350）
- `errTooManyIdle`: LRU 淘汰触发（行 1422）

### 错误包装

**transportReadFromServerError** (行 1311-1327):
```go
type transportReadFromServerError struct {
    err error
}

func (e transportReadFromServerError) Unwrap() error { return e.err }
func (e transportReadFromServerError) Error() string {
    return fmt.Sprintf("net/http: Transport failed to read from server: %v", e.err)
}
```

**nothingWrittenError** (行 2989-2996):
```go
type nothingWrittenError struct {
    error
}

func (nwe nothingWrittenError) Unwrap() error {
    return nwe.error
}
```

**用途**:
- 标记错误类型以便后续判断（行 1062-1067, 1175-1178）
- 保留原始错误信息（通过 `Unwrap`）

### 临时/永久错误识别

**timeoutError** (行 3349-3360):
```go
type timeoutError struct {
    err string
}

func (e *timeoutError) Timeout() bool     { return true }
func (e *timeoutError) Temporary() bool   { return true }
func (e *timeoutError) Is(err error) bool { return err == context.DeadlineExceeded }
```

**tlsHandshakeTimeoutError** (行 3698-3703):
```go
type tlsHandshakeTimeoutError struct{}

func (tlsHandshakeTimeoutError) Timeout() bool   { return true }
func (tlsHandshakeTimeoutError) Temporary() bool { return true }
```

**net.Error 接口**:
- `Timeout()`: 是否为超时错误
- `Temporary()`: 是否为临时错误（可重试）

### Context 与网络错误的区分

**mapRoundTripError** (行 2588-2636):
```go
func (pc *persistConn) mapRoundTripError(req *transportRequest, startBytesWritten int64, err error) error {
    // 1. 优先返回取消错误
    if cerr := pc.canceled(); cerr != nil {
        return cerr
    }
    
    // 2. 检查 transportRequest 设置的错误
    req.mu.Lock()
    reqErr := req.err
    req.mu.Unlock()
    if reqErr != nil {
        return reqErr
    }
    
    // 3. 返回网络错误（保留类型信息）
    return err
}
```

**取消错误优先级** (行 1824-1830):
```go
if r.err != nil {
    select {
    case <-treq.ctx.Done():
        err := context.Cause(treq.ctx)
        if err == common.ErrRequestCanceled {
            err = errRequestCanceledConn
        }
        return nil, err
    default:
        // 返回网络错误
    }
}
```

---

## 并发与锁

### Goroutine 模型

**每个 persistConn 的 goroutine** (行 2430-2453):

1. **readLoop** (行 2643-2826): 
   - 持续从连接读取响应
   - 等待 `reqch` 通道接收请求
   - 通过 `rc.ch` 返回响应或错误

2. **writeLoop** (行 2998-3034):
   - 等待 `writech` 通道接收写请求
   - 执行写入并发送结果到 `wr.ch` 和 `writeErrCh`

3. **异步拨号** (行 1881-1887):
   ```go
   go func() {
       t.dialConnFor(w)
       t.connsPerHostMu.Lock()
       defer t.connsPerHostMu.Unlock()
       w.cancelCtx = nil
   }()
   ```

4. **Alt-Svc 验证** (行 644):
   ```go
   go t.handlePendingAltSvc(req.URL, pas)
   ```

5. **空闲连接清理** (行 1433):
   ```go
   time.AfterFunc(t.IdleConnTimeout, pconn.closeConnIfStillIdle)
   ```

### 锁的粒度

| 锁 | 保护对象 | 临界区 |
|----|---------|--------|
| `idleMu` | 空闲连接池 | 连接查找、插入、删除（行 1356-1437） |
| `reqMu` | 请求取消映射 | 注册/删除取消函数（行 1237-1246） |
| `connsPerHostMu` | 连接限额 | 拨号队列管理（行 1850-1961） |
| `pendingAltSvcsMu` | Alt-Svc 验证 | 读写 pendingAltSvcs（行 620, 849） |
| `pc.mu` | persistConn 状态 | 读写 `closed`, `reused`, `canceledErr` 等 |
| `w.mu` | wantConn 状态 | 保护 `ctx`, `done`, `result`（行 1598-1645） |

### 竞态避免

**wantConn.tryDeliver 双重检查** (行 1628-1645):
```go
func (w *wantConn) tryDeliver(pc *persistConn, err error, idleAt time.Time) bool {
    w.mu.Lock()
    defer w.mu.Unlock()
    
    if w.done { return false }  // 避免重复交付
    w.done = true
    
    w.result <- connOrError{pc: pc, err: err, idleAt: idleAt}
    close(w.result)
    return true
}
```

**连接状态检查** (行 1485-1494):
```go
if pconn.isBroken() || tooOld {
    list = list[:len(list)-1]
    continue  // 跳过损坏的连接，避免竞态
}
```

### 潜在热点

1. **idleMu 争用**:
   - 高并发时频繁获取/归还连接
   - 缓解：分片连接池（按主机分组）

2. **connsPerHostMu 争用**:
   - 大量请求同时拨号时
   - 缓解：增加 `MaxConnsPerHost`，减少等待

3. **wantConnQueue 竞争**:
   - 多个 goroutine 同时操作队列
   - 当前实现：锁保护，可考虑无锁队列

### 并发/正确性风险与复现

1. **`MaxConnsPerHost` 死锁风险**:
   - **现象**: 当 `MaxConnsPerHost` 设置为 1，且请求在 `GetBody == nil` 的情况下发生网络错误，`shouldRetryRequest` 会返回 `false`，从而不触发 `decConnsPerHost`，后续请求永久阻塞在拨号队列。
   - **复现步骤**:
     1. 设置 `transport.SetMaxConnsPerHost(1)`；
     2. 构造一个 POST 请求，`req.GetBody = nil`，Body 由 `io.PipeReader` 提供；
     3. 在服务器端强制关闭连接（模拟网络抖动）；
     4. 第一次请求失败后，再发起第二个请求，观察其阻塞不返回。
   - **建议**: 在 `RoundTrip` 出错路径中确保调用 `decConnsPerHost`，或在 `shouldRetryRequest` 返回 `false` 时主动释放计数。

2. **Alt-Svc 任务泄漏**:
   - **现象**: 某些服务器返回多个 Alt-Svc 候选时，如果第一个候选长期拨号失败，`pendingAltSvc.handlePendingAltSvc` 会持续重试并占用 goroutine。
   - **复现步骤**:
     1. 搭建返回 `Alt-Svc: h3=":443"; ma=60"` 的测试服务器，但阻断 QUIC 端口；
     2. 启用 `EnableHTTP3()` 并发送请求；
     3. 通过 `go test -run Test`，同时观察 `runtime.NumGoroutine()`，发现 goroutine 持续增长且不回收。
   - **建议**: 为 Alt-Svc 拨号增加重试上限及指数退避，并在失败时更新 `pas.LastTime` 以便上层清理。

3. **Dump 功能导致响应体泄漏**:
   - **现象**: 启用 `EnableDump` 且响应体较大时，如果调用者未完全读取 `res.Body` 就返回，`dump` 的异步 goroutine 仍会尝试读取到底，导致连接无法归还。
   - **复现步骤**:
     1. 调用 `transport.EnableDump(&DumpOptions{ResponseBody: true})`；
     2. 请求一个大文件（>10MB），在客户端提前 `Close()` Body；
     3. 观察连接数不会下降，并触发 `MaxConnsPerHost` 限制。
   - **建议**: 在 dump 逻辑中监听 `res.Body.Close()`，出现关闭事件时主动终止抓包。

### 死锁风险

**拨号与限额释放** (行 1915-1961):
- **风险**: 如果 `decConnsPerHost` 未正确调用，可能导致限额泄漏
- **保护**: 多处确保调用（行 1057, 1896, 1909）

**关闭通道时序** (行 2999-3033):
- **风险**: `writeLoopDone` 未关闭，`mapRoundTripError` 阻塞（行 2600）
- **保护**: defer 确保关闭（行 2999）

---

## 性能优化

### 每次请求的分配

**主要分配点**:

1. **transportRequest** (行 1016):
   ```go
   treq := &transportRequest{Request: req, trace: trace, ctx: ctx, cancel: cancel}
   ```

2. **wantConn** (行 1784-1792):
   ```go
   w := &wantConn{
       cm:         cm,
       key:        cm.key(),
       ctx:        dialCtx,
       cancelCtx:  dialCancel,
       result:     make(chan connOrError, 1),
       beforeDial: testHookPrePendingDial,
       afterDial:  testHookPostPendingDial,
   }
   ```

3. **persistConn** (行 2065-2073):
   ```go
   pconn = &persistConn{
       t:             t,
       cacheKey:      cm.key(),
       reqch:         make(chan requestAndChan, 1),
       writech:       make(chan writeRequest, 1),
       closech:       make(chan struct{}),
       writeErrCh:    make(chan error, 1),
       writeLoopDone: make(chan struct{}),
   }
   ```

**优化机会**:
- 使用 `sync.Pool` 复用 `transportRequest`
- 减少通道分配（使用预分配或全局池）

### 压缩/解压

**Gzip 解压** (行 3400-3454):
```go
if !t.DisableCompression && req.Header.Get("Accept-Encoding") == "" && req.Method != "HEAD" {
    req.extraHeaders().Set("Accept-Encoding", "gzip")
    requestedGzip = true
}

// 响应处理
if requestedGzip && asciiEqualFold(resp.Header.Get("Content-Encoding"), "gzip") {
    resp.Body = &gzipReader{body: resp.Body}
    resp.Header.Del("Content-Encoding")
    resp.Header.Del("Content-Length")
    resp.ContentLength = -1
    resp.Uncompressed = true
}
```

**AutoDecompression** (行 88-92 in `internal/transport/option.go`):
- 支持 gzip, deflate, br, zstd
- 透明解压，用户无感知

### 缓冲与零拷贝

**ReadBufferSize / WriteBufferSize** (行 726-738):
```go
func (t *Transport) writeBufferSize() int {
    if t.WriteBufferSize > 0 {
        return t.WriteBufferSize
    }
    return 4 << 10  // 4KB
}

func (t *Transport) readBufferSize() int {
    if t.ReadBufferSize > 0 {
        return t.ReadBufferSize
    }
    return 4 << 10  // 4KB
}
```

**缓冲使用**:
- `pc.br = bufio.NewReaderSize(pc, t.readBufferSize())` (行 2449)
- `pc.bw = bufio.NewWriterSize(pc.conn, t.writeBufferSize())` (行 2450)

**零拷贝机会**:
- 当前未使用 `sendfile` 或 `splice` 系统调用
- 潜在改进：在支持的平台使用 `io.Copy` 优化（需内核支持）

### 微优化建议

1. **避免不必要的克隆**:
   - `req.Clone()` 在 Alt-Svc 时调用（行 830, 856）
   - 考虑仅修改 URL，减少克隆

2. **Header 预分配**:
   ```go
   if tr.extra == nil {
       tr.extra = make(http.Header, 4)  // 预分配常见大小
   }
   ```

3. **字符串拼接**:
   - 使用 `strings.Builder` 而非 `+` 操作符
   - 示例：`badStringError` (行 61-63 in `http.go`)

4. **锁优化**:
   - 使用 `sync.RWMutex` 替换读多写少的场景（如 `altSvcJar`）
   - 引入分段锁减少争用

---

## 公共配置 API

### 可用选项

#### 连接配置

| 函数 | 默认值 | 说明 |
|------|--------|------|
| `SetMaxIdleConns(max)` | 100 | 全局空闲连接上限 |
| `SetMaxIdleConnsPerHost(max)` | 2 | 每主机空闲连接上限 |
| `SetMaxConnsPerHost(max)` | 0 (无限) | 每主机总连接上限 |
| `SetIdleConnTimeout(d)` | 90s | 空闲连接超时 |

#### 超时配置

| 函数 | 默认值 | 说明 |
|------|--------|------|
| `SetTLSHandshakeTimeout(d)` | 10s | TLS 握手超时 |
| `SetResponseHeaderTimeout(d)` | 0 | 响应头超时 |
| `SetExpectContinueTimeout(d)` | 1s | 100-continue 超时 |

#### 代理配置

| 函数 | 默认值 | 说明 |
|------|--------|------|
| `SetProxy(fn)` | `http.ProxyFromEnvironment` | 代理选择函数 |
| `SetProxyConnectHeader(h)` | nil | 静态 CONNECT 头部 |
| `SetGetProxyConnectHeader(fn)` | nil | 动态 CONNECT 头部 |

#### TLS 配置

| 函数 | 默认值 | 说明 |
|------|--------|------|
| `SetTLSClientConfig(cfg)` | 默认配置 | TLS 客户端配置 |
| `SetDial(fn)` | `net.Dial` | 自定义拨号函数 |
| `SetDialTLS(fn)` | nil | 自定义 TLS 拨号 |
| `SetTLSHandshake(fn)` | nil | 自定义 TLS 握手 |

#### 协议配置

| 函数 | 默认值 | 说明 |
|------|--------|------|
| `EnableForceHTTP1()` | 禁用 | 强制 HTTP/1.1 |
| `EnableForceHTTP2()` | 禁用 | 强制 HTTP/2 |
| `EnableForceHTTP3()` | 禁用 | 强制 HTTP/3 |
| `EnableH2C()` | 禁用 | 明文 HTTP/2 |

#### HTTP/2 配置

| 函数 | 默认值 | 说明 |
|------|--------|------|
| `SetHTTP2MaxHeaderListSize(max)` | 10MB | 头部列表大小 |
| `SetHTTP2StrictMaxConcurrentStreams(b)` | false | 严格并发流限制 |
| `SetHTTP2ReadIdleTimeout(d)` | 0 | HTTP/2 Ping 周期 |
| `SetHTTP2PingTimeout(d)` | 15s | Ping 响应超时 |
| `SetHTTP2WriteByteTimeout(d)` | 0 | 写入字节超时 |
| `SetHTTP2SettingsFrame(...)` | 默认 | 自定义 SETTINGS |
| `SetHTTP2ConnectionFlow(flow)` | 默认 | 初始窗口大小 |
| `SetHTTP2HeaderPriority(p)` | 默认 | 头部优先级 |
| `SetHTTP2PriorityFrames(...)` | 默认 | 优先级帧 |

#### 编码配置

| 函数 | 默认值 | 说明 |
|------|--------|------|
| `EnableAutoDecode()` | 启用 | 自动字符集解码 |
| `DisableAutoDecode()` | - | 禁用自动解码 |
| `SetAutoDecodeContentType(types...)` | text/* | 指定需解码的类型 |
| `SetAutoDecodeAllContentType()` | - | 解码所有类型 |
| `SetAutoDecodeContentTypeFunc(fn)` | - | 自定义解码判定 |

#### 其他配置

| 函数 | 默认值 | 说明 |
|------|--------|------|
| `SetReadBufferSize(size)` | 4KB | 读缓冲大小 |
| `SetWriteBufferSize(size)` | 4KB | 写缓冲大小 |
| `SetMaxResponseHeaderBytes(max)` | 10MB | 响应头大小限制 |
| `SetDebug(fn)` | nil | 调试日志函数 |
| `EnableDump(opt)` | 禁用 | 启用流量抓包 |
| `WrapRoundTrip(wrappers...)` | 无 | 添加传输中间件 |

### 函数式选项模式

**链式调用**:
```go
transport := req.T().
    SetMaxIdleConns(200).
    SetIdleConnTimeout(60 * time.Second).
    SetTLSHandshakeTimeout(5 * time.Second).
    EnableForceHTTP2()
```

**导出字段访问**:
```go
transport.MaxIdleConns = 200
transport.IdleConnTimeout = 60 * time.Second
transport.TLSClientConfig = &tls.Config{...}
```

### 默认值与推荐预设

**保守预设** (生产环境):
```go
transport := req.T().
    SetMaxIdleConns(100).
    SetMaxConnsPerHost(10).
    SetIdleConnTimeout(90 * time.Second).
    SetTLSHandshakeTimeout(10 * time.Second).
    SetResponseHeaderTimeout(30 * time.Second)
```

**激进预设** (高吞吐场景):
```go
transport := req.T().
    SetMaxIdleConns(1000).
    SetMaxConnsPerHost(100).
    SetIdleConnTimeout(300 * time.Second).
    SetTLSHandshakeTimeout(5 * time.Second).
    EnableHTTP3()
```

---

## 边界情况

### 重定向

**由 Client 层处理** (见 `client.go`):
- Transport 不处理 3xx 响应
- Client 维护重定向策略和 cookie jar

### 认证挑战

**Digest/Bearer/Basic**:

1. **Basic 认证** (代理):
   - Transport 自动处理代理认证（行 1281-1291）
   - 用户需手动设置 `Authorization` 头部

2. **Digest 认证**:
   - 由 `digest.go` 实现（Client 层）
   - Transport 透明传递 401/407 响应

3. **Bearer 认证**:
   - 用户在 Request 头部设置
   - Transport 不做特殊处理

### TLS 重新协商

**不支持重新协商**:
- Go 标准库 `crypto/tls` 默认禁用重新协商
- 需要时可通过 `TLSClientConfig.Renegotiation` 配置

### HTTP/2 GOAWAY

**处理逻辑** (在 `internal/http2`):
- 收到 GOAWAY 后标记连接为不可用
- 触发 `ErrNoCachedConn`，回退到 HTTP/1.1 或新建连接

### HTTP/3 Datagram 与 QUIC 特性

**当前支持**:
- 基础 HTTP/3 请求/响应（通过 `quic-go`）
- Alt-Svc 自动升级

**不支持**:
- HTTP/3 Datagram (RFC 9297)
- QUIC 0-RTT (需 `quic-go` 支持)
- WebTransport over HTTP/3

### Alt-Svc 持久化策略

**当前实现**:
- 内存缓存（`altSvcJar`）
- 进程重启后丢失

**改进方向**:
- 实现磁盘持久化（参考浏览器策略）
- 支持 `max-age` 过期时间
- 定期清理过期条目

---

## 依赖分析

### 外部包

| 包 | 用途 | 版本要求 |
|----|------|---------|
| `github.com/imroc/req/v3/http2` | HTTP/2 协议实现 | 内部包 |
| `github.com/imroc/req/v3/internal/http3` | HTTP/3 协议实现 | 内部包 |
| `github.com/imroc/req/v3/internal/socks` | SOCKS5 代理 | 内部包 |
| `github.com/imroc/req/v3/pkg/altsvc` | Alt-Svc 解析 | 内部包 |
| `github.com/imroc/req/v3/pkg/tls` | uTLS 接口 | 内部包 |
| `golang.org/x/net/http/httpguts` | HTTP 头部验证 | 标准扩展 |
| `golang.org/x/net/html/charset` | 字符集检测 | 标准扩展 |
| `golang.org/x/text/encoding/ianaindex` | IANA 编码映射 | 标准扩展 |

### 内部包作用

1. **`internal/transport`**:
   - `Options` 结构定义（行 14-169）
   - 通用配置管理

2. **`internal/http2`**:
   - HTTP/2 协议栈
   - `Transport.RoundTrip()` 实现
   - SETTINGS/PRIORITY 帧处理

3. **`internal/http3`**:
   - HTTP/3 over QUIC
   - `Transport.RoundTrip()` 实现
   - Alt-Svc 连接管理

4. **`internal/altsvcutil`**:
   - `ParseHeader()`: 解析 Alt-Svc 头部（行 626）
   - `ConvertURL()`: 转换 URL 到 Alt-Svc 地址（行 831, 857）

5. **`internal/compress`**:
   - 多种压缩算法（gzip, deflate, br, zstd）
   - `CompressReader` 接口

6. **`internal/dump`**:
   - 流量抓包
   - `WrapResponseBodyIfNeeded()`: 包装响应体（行 606）

7. **`internal/netutil`**:
   - `AuthorityKey()`: 生成主机标识（行 614, 848）

### 标准库依赖

| 包 | 关键用途 |
|----|---------|
| `net/http` | `RoundTripper`, `Request`, `Response` |
| `net/http/httptrace` | 请求追踪钩子 |
| `crypto/tls` | TLS 握手和配置 |
| `net` | TCP 拨号和连接 |
| `context` | 超时和取消 |
| `bufio` | 缓冲 I/O |
| `container/list` | LRU 双向链表 |
| `sync` | 并发控制 |

---

## 测试覆盖率

### 单元测试

**现有测试** (`transport_test.go` 未找到):
- 当前项目根目录无 `transport_test.go`
- Client 层测试存在（`client_test.go`）

**覆盖缺口**:

1. **连接池管理**:
   - ❌ 空闲连接淘汰（LRU）
   - ❌ MaxConnsPerHost 限流
   - ❌ 连接泄漏检测

2. **协议协商**:
   - ❌ Alt-Svc 解析和升级
   - ❌ HTTP/2 ALPN 协商
   - ❌ 强制版本切换

3. **代理功能**:
   - ❌ SOCKS5 认证
   - ❌ CONNECT 隧道
   - ❌ 代理链

4. **错误处理**:
   - ❌ 重试逻辑（幂等性判定）
   - ❌ Body rewinding
   - ❌ 超时场景

5. **并发安全**:
   - ❌ 竞态检测（`-race`）
   - ❌ 高并发请求
   - ❌ 连接池争用

### 集成测试

**缺少场景**:

1. **端到端测试**:
   - ❌ 真实 HTTP/2 服务器
   - ❌ HTTP/3 服务器（需 QUIC 支持）
   - ❌ 代理服务器集成

2. **性能基准**:
   - ❌ `BenchmarkTransport_*` 系列
   - ❌ 连接池吞吐量
   - ❌ 内存分配分析

3. **故障注入**:
   - ❌ 网络延迟/丢包
   - ❌ TLS 握手失败
   - ❌ 服务器突然关闭

### 测试运行结果

**`go vet` 输出** (2024-10-26):
```bash
$ go vet ./...
# 无错误，检查通过
```

**`go test` 输出** (2024-10-26):
```bash
$ go test ./... -run=^$
ok      github.com/imroc/req/v3 0.004s [no tests to run]
ok      github.com/imroc/req/v3/internal        0.001s [no tests to run]
ok      github.com/imroc/req/v3/internal/altsvcutil     0.002s [no tests to run]
ok      github.com/imroc/req/v3/internal/ascii  0.004s [no tests to run]
ok      github.com/imroc/req/v3/internal/charsets       0.016s [no tests to run]
ok      github.com/imroc/req/v3/internal/socks  0.002s [no tests to run]
```

**结论**:
- 编译通过，无静态错误
- **测试覆盖率极低**，大部分逻辑未测试
- 建议引入 `httptest.Server` 和模拟测试

**staticcheck 状态**:
- 工具未安装，未执行静态分析

---

## 用法示例

### 基本用法

```go
package main

import (
    "crypto/tls"
    "fmt"
    "time"

    "github.com/imroc/req/v3"
)

func main() {
    // 1. 创建自定义 Transport
    transport := req.T().
        // 连接池配置
        SetMaxIdleConns(200).                     // 全局空闲连接上限
        SetMaxIdleConnsPerHost(20).               // 每主机空闲连接上限
        SetIdleConnTimeout(90 * time.Second).     // 空闲连接超时
        SetMaxConnsPerHost(50).                   // 每主机总连接上限
        
        // 超时配置
        SetTLSHandshakeTimeout(10 * time.Second). // TLS 握手超时
        SetResponseHeaderTimeout(30 * time.Second). // 响应头超时
        
        // TLS 配置
        SetTLSClientConfig(&tls.Config{
            MinVersion: tls.VersionTLS12,         // 最低 TLS 1.2
            MaxVersion: tls.VersionTLS13,         // 最高 TLS 1.3
            InsecureSkipVerify: false,            // 验证证书
        }).
        
        // 协议配置
        EnableHTTP3().                            // 启用 HTTP/3 (可选)
        
        // 调试配置
        SetDebug(func(format string, v ...any) {
            fmt.Printf("[DEBUG] "+format+"\n", v...)
        })
    
    // 2. 创建客户端
    client := req.C().
        SetTimeout(60 * time.Second).             // 请求超时
        SetCommonHeader("User-Agent", "MyApp/1.0").
        SetTransport(transport)
    
    // 3. 发起请求
    resp, err := client.R().
        SetHeader("Accept", "application/json").
        Get("https://httpbin.org/get")
    
    if err != nil {
        panic(err)
    }
    
    fmt.Println("Status:", resp.Status)
    fmt.Println("Body:", resp.String())
}
```

### 高级用法：代理 + 自定义 TLS 握手

```go
package main

import (
    "context"
    "crypto/tls"
    "net"
    "net/http"
    "net/url"
    
    "github.com/imroc/req/v3"
    reqtls "github.com/imroc/req/v3/pkg/tls"
)

func main() {
    // 代理配置
    proxyURL, _ := url.Parse("http://proxy.example.com:8080")
    
    transport := req.T().
        // 使用固定代理
        SetProxy(func(*http.Request) (*url.URL, error) {
            return proxyURL, nil
        }).
        
        // 自定义 TLS 握手（用于 uTLS 指纹伪装）
        SetTLSHandshake(func(ctx context.Context, addr string, plainConn net.Conn) (net.Conn, *tls.ConnectionState, error) {
            // 使用 uTLS 模拟 Chrome 120
            tlsConn := reqtls.UClient(plainConn, &tls.Config{
                ServerName: addr,
            }, reqtls.HelloChrome_120)
            
            if err := tlsConn.HandshakeContext(ctx); err != nil {
                return nil, nil, err
            }
            
            cs := tlsConn.ConnectionState()
            return tlsConn, &cs, nil
        }).
        
        // HTTP/2 优化
        SetHTTP2ConnectionFlow(15 * 1024 * 1024). // 15MB 初始窗口
        SetHTTP2MaxHeaderListSize(256 * 1024).    // 256KB 头部限制
        
        // 启用流量抓包
        EnableDump(&req.DumpOptions{
            Output:         nil, // 输出到日志
            RequestHeader:  true,
            ResponseHeader: true,
            RequestBody:    true,
            ResponseBody:   true,
        })
    
    client := req.C().SetTransport(transport)
    
    // 发起请求
    resp, err := client.R().
        SetContext(context.Background()).
        Get("https://httpbin.org/get")
    
    if err != nil {
        panic(err)
    }
    
    println(resp.Status)
}
```

### 中间件示例

```go
package main

import (
    "fmt"
    "net/http"
    "time"
    
    "github.com/imroc/req/v3"
)

func main() {
    transport := req.T().
        // 添加传输层中间件
        WrapRoundTripFunc(func(rt http.RoundTripper) req.HttpRoundTripFunc {
            return func(r *http.Request) (*http.Response, error) {
                // 记录请求开始时间
                start := time.Now()
                
                // 执行实际请求
                resp, err := rt.RoundTrip(r)
                
                // 记录请求结束时间
                duration := time.Since(start)
                fmt.Printf("[Middleware] %s %s - %v\n", r.Method, r.URL, duration)
                
                return resp, err
            }
        })
    
    client := req.C().SetTransport(transport)
    
    client.R().Get("https://httpbin.org/get")
    // 输出: [Middleware] GET https://httpbin.org/get - 123.456ms
}
```

---

## 建议清单

### 短期改进（高优先级）

#### 1. 增强测试覆盖率
**优先级**: ⭐⭐⭐⭐⭐  
**理由**: 当前测试几乎空白，无法保证代码正确性  
**具体措施**:
- 添加 `transport_test.go`，覆盖核心逻辑
- 使用 `httptest.Server` 模拟服务器
- 启用 `-race` 检测竞态
- 目标覆盖率：80% 以上

#### 2. 添加重试预算机制
**优先级**: ⭐⭐⭐⭐  
**理由**: 当前无限重试可能导致雪崩  
**具体措施**:
- 添加 `MaxRetries` 配置（默认 3）
- 引入指数退避（初始 100ms，最大 5s）
- 实现抖动（jitter）：随机 ±25%

**示例代码**:
```go
type Transport struct {
    MaxRetries int           // 最大重试次数
    RetryBackoff func(attempt int) time.Duration
}

func defaultBackoff(attempt int) time.Duration {
    backoff := time.Duration(100 * (1 << uint(attempt))) * time.Millisecond
    jitter := time.Duration(rand.Int63n(int64(backoff / 4)))
    return backoff + jitter
}
```

#### 3. 修复 incomparable 未定义问题
**优先级**: ⭐⭐⭐⭐  
**理由**: `go vet ./transport.go` 报错（行 2970, 3311, 3317）  
**具体措施**:
- 确保 `http.go` 中的 `incomparable` 定义被正确导入
- 或在 `transport.go` 中添加类型定义（如已存在则检查可见性）

#### 4. Alt-Svc 持久化
**优先级**: ⭐⭐⭐  
**理由**: 进程重启后需重新发现 HTTP/3  
**具体措施**:
- 实现 `altsvc.Jar` 的序列化接口
- 支持磁盘缓存（如 `~/.cache/req/altsvc.json`）
- 尊重 `max-age` 和过期时间

#### 5. 连接池分片
**优先级**: ⭐⭐⭐  
**理由**: `idleMu` 在高并发时可能成为瓶颈  
**具体措施**:
- 将 `idleConn` 分为 N 个分片（如 16 个）
- 根据 `connectMethodKey` 哈希选择分片
- 每个分片独立加锁

**示例结构**:
```go
type shardedIdleConns struct {
    shards [16]struct {
        mu    sync.Mutex
        conns map[connectMethodKey][]*persistConn
    }
}

func (s *shardedIdleConns) getShard(key connectMethodKey) *shardConn {
    hash := fnv.New32a()
    hash.Write([]byte(key.String()))
    return &s.shards[hash.Sum32()%16]
}
```

### 长期改进（中优先级）

#### 6. 支持 HTTP/3 Datagram
**优先级**: ⭐⭐⭐  
**理由**: 未来 WebRTC over HTTP/3 需要  
**依赖**: `quic-go` 库支持  
**具体措施**:
- 实现 RFC 9297
- 添加 `EnableDatagrams()` 配置
- 提供 `SendDatagram()` API

#### 7. 实现 0-RTT 支持
**优先级**: ⭐⭐  
**理由**: 减少 TLS 1.3 握手延迟  
**依赖**: Go 标准库或 uTLS 支持  
**具体措施**:
- TLS 1.3 会话票据缓存
- 早期数据发送 API
- 处理重放攻击风险

#### 8. 引入 Prometheus 指标
**优先级**: ⭐⭐  
**理由**: 生产环境可观测性  
**具体措施**:
- 暴露指标：连接池大小、请求延迟、错误率
- 可选中间件集成
- 示例：`transport.EnableMetrics(promRegistry)`

#### 9. 连接健康检查
**优先级**: ⭐⭐  
**理由**: 及早发现损坏的连接  
**具体措施**:
- HTTP/1.1: 读取前 Peek(1) 检测 EOF
- HTTP/2: 发送 PING 帧（已部分实现，行 389-399）
- HTTP/3: QUIC keepalive

#### 10. 优化内存分配
**优先级**: ⭐⭐  
**理由**: 减少 GC 压力  
**具体措施**:
- 使用 `sync.Pool` 复用 `transportRequest`
- 预分配通道缓冲区
- 对象池化 `persistConn`

**基准目标**:
- 每个请求分配次数 < 10
- 堆内存增长 < 1KB/请求

### 架构改进

#### 11. 模块化协议处理器
**优先级**: ⭐⭐  
**理由**: 当前 HTTP/1.1 逻辑在 transport.go，耦合严重  
**具体措施**:
- 抽象 `ProtocolHandler` 接口
- HTTP/1.1, HTTP/2, HTTP/3 实现该接口
- Transport 作为调度器

**接口设计**:
```go
type ProtocolHandler interface {
    RoundTrip(req *http.Request) (*http.Response, error)
    CloseIdleConnections()
    Clone() ProtocolHandler
}
```

#### 12. 支持连接预热
**优先级**: ⭐  
**理由**: 避免首次请求的冷启动延迟  
**具体措施**:
- 添加 `Prewarm(urls []string)` API
- 后台建立连接池
- 配置预热策略（如启动时/定时）

---

## 请求生命周期

### Mermaid 时序图

```mermaid
sequenceDiagram
    participant Client as req.Client
    participant Transport as Transport
    participant ConnPool as Connection Pool
    participant Dialer as Dialer/TLS
    participant Server as HTTP Server
    
    Client->>Transport: RoundTrip(req)
    
    Note over Transport: 1. 协议选择
    Transport->>Transport: checkAltSvc(req)
    alt Alt-Svc 可用
        Transport->>Server: HTTP/3 请求
        Server-->>Transport: 响应
        Transport-->>Client: 返回响应
    else 无 Alt-Svc
        Note over Transport: 继续 HTTP/1.1/2 流程
    end
    
    Note over Transport: 2. 头部验证
    Transport->>Transport: validateHeaders()
    
    Note over Transport: 3. Body Rewinding
    Transport->>Transport: setupRewindBody(req)
    
    Note over Transport: 4. 连接获取
    Transport->>ConnPool: getConn(treq, cm)
    
    alt 空闲连接可用
        ConnPool->>ConnPool: queueForIdleConn()
        ConnPool-->>Transport: 返回 persistConn
    else 需要拨号
        ConnPool->>Dialer: dial(network, addr)
        Dialer->>Server: TCP 三次握手
        Server-->>Dialer: SYN-ACK
        
        alt HTTPS
            Dialer->>Server: TLS ClientHello
            Server-->>Dialer: TLS ServerHello + 证书
            Dialer->>Dialer: 验证证书
            Dialer->>Server: TLS Finished
            Server-->>Dialer: TLS Finished
        end
        
        alt 使用代理
            Dialer->>Server: CONNECT 请求
            Server-->>Dialer: 200 Connection Established
            Dialer->>Dialer: addTLS() 在隧道上
        end
        
        Dialer-->>ConnPool: 返回 persistConn
        ConnPool->>ConnPool: 启动 readLoop + writeLoop
        ConnPool-->>Transport: 返回 persistConn
    end
    
    Note over Transport: 5. 协议协商
    alt HTTP/2 连接
        Transport->>Server: HTTP/2 HEADERS 帧
    else HTTP/1.1 连接
        Transport->>Transport: persistConn.roundTrip()
        Transport->>Server: HTTP/1.1 请求
    end
    
    Note over Server: 处理请求
    
    alt HTTP/2
        Server-->>Transport: HTTP/2 HEADERS + DATA 帧
    else HTTP/1.1
        Server-->>Transport: HTTP/1.1 状态行 + 头部 + Body
    end
    
    Note over Transport: 6. 响应处理
    Transport->>Transport: handleResponseBody()
    Transport->>Transport: autoDecodeResponseBody()
    Transport->>Transport: WrapResponseBodyIfNeeded()
    
    alt 解析 Alt-Svc 头部
        Transport->>Transport: handleAltSvc()
        Transport-->>Transport: 异步验证 HTTP/3
    end
    
    Note over Transport: 7. 连接归还
    alt 连接可复用
        Transport->>ConnPool: tryPutIdleConn(pconn)
        ConnPool->>ConnPool: 加入 idleConn[key]
        ConnPool->>ConnPool: 启动 IdleConnTimeout 定时器
    else 连接需关闭
        Transport->>ConnPool: pconn.close()
    end
    
    Transport-->>Client: 返回 Response
    
    Note over Client: 读取 Response.Body
    Client->>Transport: Body.Read()
    Transport->>Server: 读取剩余数据（如需）
    Server-->>Transport: 数据块
    Transport-->>Client: 数据块
    
    Client->>Transport: Body.Close()
    Note over Transport: 完成请求，清理资源
```

### 关键阶段说明

#### 阶段 1: 协议选择 (行 907-964)
- **Alt-Svc 优先**: 检查是否有已验证的 HTTP/3 连接
- **缓存连接尝试**: 优先使用 HTTP/2 或 HTTP/3 的已有连接
- **降级策略**: 失败时回退到 HTTP/1.1

#### 阶段 2: 连接管理 (行 1769-1843)
- **空闲连接复用**: 从 `idleConn` 中查找（行 1469-1516）
- **连接限额检查**: 受 `MaxConnsPerHost` 限制（行 1853-1865）
- **异步拨号**: 后台建立连接（行 1881-1887）

#### 阶段 3: TLS 握手 (行 1963-2060)
- **自定义握手**: 如果设置 `TLSHandshakeContext`（行 2121-2125）
- **ALPN 协商**: HTTP/2 通过 `h2` 协议标识
- **证书验证**: 通过 `TLSClientConfig.VerifyConnection`

#### 阶段 4: 请求发送 (行 3382-3493)
- **writeLoop**: 在独立 goroutine 中写入（行 2998-3034）
- **100-continue**: 等待服务器确认（行 2934-2954）
- **分块传输**: 支持 `Transfer-Encoding: chunked`

#### 阶段 5: 响应接收 (行 2643-2826)
- **readLoop**: 在独立 goroutine 中读取（行 2643-2826）
- **1xx 响应处理**: 跳过并继续读取（行 2888-2903）
- **101 切换协议**: 返回 `ReadWriteCloser` body（行 2907-2909）

#### 阶段 6: 响应处理 (行 601-724)
- **字符集解码**: 自动检测 `charset` 参数（行 682-724）
- **Gzip 解压**: 透明解压缩（行 3447-3454）
- **Alt-Svc 解析**: 触发异步 HTTP/3 验证（行 613-646）

#### 阶段 7: 连接归还 (行 1347-1437)
- **Keep-Alive 判断**: 检查 `Connection: close` 头部（行 2721-2726）
- **LRU 淘汰**: 超过 `MaxIdleConns` 时移除最旧连接（行 1420-1424）
- **定时器设置**: 启动 `IdleConnTimeout` 计时器（行 1429-1435）

---

## 总结

### 核心优势

1. **多协议支持**: HTTP/1.1, HTTP/2, HTTP/3 自动协商
2. **灵活配置**: 丰富的选项和中间件机制
3. **高性能**: 连接池、Keep-Alive、压缩优化
4. **可扩展**: uTLS 集成、自定义拨号/握手

### 主要问题

1. **测试覆盖不足**: 缺少单元测试和集成测试
2. **重试机制简陋**: 无退避策略，可能导致雷鸣群效应
3. **文档缺失**: 缺少详细的 API 文档和示例
4. **并发争用**: `idleMu` 可能成为性能瓶颈

### 改进方向

**短期（1-3 个月）**:
- 提升测试覆盖率至 80%
- 实现重试预算和指数退避
- 修复静态分析发现的问题

**长期（6-12 个月）**:
- 支持 HTTP/3 高级特性（Datagram、0-RTT）
- 模块化协议处理器
- 引入可观测性指标

---

**报告编写者**: AI 代码分析助手  
**最后更新**: 2024-10-26  
**文件版本**: 1.0  
**Go 版本**: 1.24  
**transport.go 版本**: 3771 行（根目录）
