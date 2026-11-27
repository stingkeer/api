# WebSocket

The framework provides first-class declarative WebSocket support with automatic parameter binding, pre-upgrade middleware enforcement, configurable handshakes, lifecycle management, room broadcasting (`Hub`), and a generic typed event router (`Router`).

## Quick Start

Register a WebSocket endpoint with `api.WS` and inject `*ws.Conn`:

```go
import (
    "go.aew.app/api.v1"
    "go.aew.app/api.v1/kit/ws"
)

api.WS(func(room string, c *ws.Conn) {
    _ = c.SendJSON(map[string]string{"joined": room})

    c.ReceiveMessage(func(msg ws.Message) error {
        return c.SendText(room + ": " + msg.Text())
    })
}, "/ws/<room>")
```

Connect from JavaScript:

```javascript
const sock = new WebSocket("ws://localhost:8080/ws/lobby");
sock.onmessage = (event) => console.log(event.data);
sock.send("hello");
```

> Plain HTTP requests to a WebSocket route automatically receive `426 Upgrade Required` (with `Upgrade: websocket`) without invoking the handler. The legacy `api.GET(func(w *ws.WSCtx), "/ws")` style remains fully supported (`ws.WSCtx` is an alias for `ws.Conn`).

---

## Route & Global Configuration

Configure origin policy, heartbeats, read limits, async write queues, subprotocols, and compression per route:

```go
api.WS(func(c *ws.Conn) {
    c.ReceiveMessage(func(msg ws.Message) error {
        return c.SendText(msg.Text())
    })
}, "/ws",
    ws.WithAllowedOrigins("https://app.example.com", "http://localhost:3000"),
    ws.WithReadLimit(2<<20),            // 2MB max inbound message
    ws.WithWriteWait(10*time.Second),   // write deadline
    ws.WithPongWait(60*time.Second),    // read / pong timeout
    ws.WithPingPeriod(30*time.Second),  // ping interval (<0 disables pings)
    ws.WithWriteQueue(128),             // bounded async send queue
    ws.WithSubprotocols("chat.v1"),
    ws.WithCompression(true),
)
```

Origin validation defaults to `ws.CheckSameOrigin` (protects against CSWSH; non-browser clients without an `Origin` header are allowed). To adjust global defaults:

```go
ws.SetDefaultConfig(
    ws.WithCheckOrigin(ws.AllowAllOrigins), // only when cross-origin browsers are intended
    ws.WithWriteQueue(64),
)
```

---

## Pre-Upgrade Auth & Conditional Upgrade

### 1. Middleware & Required Parameters (validated before upgrade)

Route middleware and regular/required parameters (`def.StringReq`, etc.) always execute **before** the WebSocket handshake:

```go
api.WS(func(token def.StringReq, c *ws.Conn) {
    c.Wait()
}, "/ws/secure").SetMiddleware(authMiddleware)
```

### 2. Conditional Upgrade (`*ws.Upgrader`)

Inject `*ws.Upgrader` when the handler itself decides whether to return a normal HTTP error (e.g. 403/404) or proceed with the upgrade:

```go
api.WS(func(room string, up *ws.Upgrader) any {
    if !roomExists(room) {
        return api.NewResp(map[string]string{"error": "room not found"}).SetCode(404)
    }
    conn, err := up.Upgrade(nil)
    if err != nil {
        return nil
    }
    conn.ReceiveMessage(func(msg ws.Message) error {
        return conn.SendText(msg.Text())
    })
    return nil
}, "/ws/room/<room>")
```

---

## Conn API

| Method | Description |
|--------|-------------|
| `ReceiveMessage(f func(ws.Message) error)` | Blocking receive loop with panic recovery and auto-close |
| `Receive(f func(int, []byte))` | Backwards-compatible blocking receive loop with panic recovery |
| `Wait()` | Blocking read pump for push-only connections (processes Pong/Close immediately) |
| `ReadMessage() (ws.Message, error)` / `ReadJSON(v any) error` | Read a single message or JSON payload |
| `SendText(string) error` | Send UTF-8 text message (with write deadline) |
| `SendBinary([]byte) error` | Send binary message (with write deadline) |
| `SendJSON(any) error` / `WriteJSON(any) error` | Marshal JSON outside the lock and send text frame |
| `Send(any) error` | Encode with `def.Serialize` and send (never panics) |
| `Read([]byte)` / `Write([]byte)` | `io.ReadWriter` compatibility |
| `Context() context.Context` / `Done() <-chan struct{}` | Canceled/closed when the connection closes |
| `Set(k, v)` / `Get(k)` / `GetString(k)` / `Delete(k)` | Concurrency-safe per-connection metadata |
| `OnClose(func())` / `OnError(func(error))` | Lifecycle hooks (supports multiple listeners) |
| `ID()` / `Request()` / `RemoteAddr()` / `Subprotocol()` | Connection identity and handshake metadata |
| `Close()` / `CloseWith(code, reason)` | Idempotent graceful close |

---

## Connection Hubs, Rooms & Broadcasting (`ws.Hub`)

Use isolated `ws.Hub` instances for multi-device keys, rooms, eviction policies, and single-encode broadcasting:

```go
var chatHub = ws.NewHub(
    ws.WithHubMaxConns(10000),
    ws.WithMaxConnsPerKey(1, ws.ReplaceOldest), // kick previous session on new login
)

api.WS(func(room, userId string, c *ws.Conn) {
    _ = chatHub.Register(userId, c)
    _ = chatHub.Join(room, c)
    // Automatically unregistered from keys and all rooms on close.

    c.ReceiveMessage(func(msg ws.Message) error {
        chatHub.BroadcastRoom(room, map[string]string{
            "from": userId,
            "text": msg.Text(),
        }, c)
        return nil
    })
}, "/ws/chat/<room>")

chatHub.SendTo("user_123", map[string]string{"notice": "new message"})
chatHub.BroadcastRoom("lobby", "server announcement")
```

Legacy `c.SetWsLabel("user_123")` and `ws.GetCtx("user_123")` remain supported via `DefaultHub()`.

---

## Typed Event Router (`ws.Router`)

Dispatch JSON envelope messages (`{"type": "...", "data": ...}` by default) to typed Go handlers using `ws.On[T]`:

```go
type ChatReq struct {
    Text string `json:"text"`
}

router := ws.NewRouter(
    ws.WithRouterErrorHandler(func(c *ws.Conn, event string, err error) {
        _ = c.SendJSON(map[string]string{"event": event, "error": err.Error()})
    }),
)

ws.On(router, "chat", func(c *ws.Conn, req ChatReq) error {
    return c.SendJSON(map[string]string{"echo": req.Text})
})

ws.On(router, "ping", func(c *ws.Conn, _ struct{}) error {
    return c.SendText("pong")
})

api.WS(func(c *ws.Conn) {
    router.Serve(c)
}, "/ws/rpc")
```

---

## Global Limits & Graceful Shutdown

```go
ws.SetMaxConnections(10000) // Rejects excess handshakes with HTTP 503

ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
defer cancel()
_ = ws.Shutdown(ctx) // Sends CloseGoingAway to all active connections
```
