# WebSocket

框架提供一等公民的声明式 WebSocket 支持，结合路由参数绑定、中间件鉴权、可配置握手、连接生命周期管理、房间广播（`Hub`）以及强类型事件路由（`Router`）。

## 快速开始

使用 `api.WS` 注册 WebSocket 路由，注入 `*ws.Conn` 即可在参数校验通过后自动完成协议升级：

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

JavaScript 连接示例：

```javascript
const sock = new WebSocket("ws://localhost:8080/ws/lobby");
sock.onmessage = (event) => console.log(event.data);
sock.send("hello");
```

> **说明**：普通 HTTP 请求访问 WebSocket 路由会自动返回 `426 Upgrade Required`（携带 `Upgrade: websocket` 响应头），不会触发 handler；旧的 `api.GET(func(w *ws.WSCtx), "/ws")` 写法仍然完全兼容（`ws.WSCtx` 为 `ws.Conn` 的别名）。

---

## 路由级与全局配置

通过选项按路由配置安全策略、心跳、消息大小限制、异步写队列、子协议和压缩：

```go
api.WS(func(c *ws.Conn) {
    c.ReceiveMessage(func(msg ws.Message) error {
        return c.SendText(msg.Text())
    })
}, "/ws",
    ws.WithAllowedOrigins("https://app.example.com", "http://localhost:3000"),
    ws.WithReadLimit(2<<20),            // 单条消息最大 2MB
    ws.WithWriteWait(10*time.Second),   // 写超时
    ws.WithPongWait(60*time.Second),    // 读/Pong 超时
    ws.WithPingPeriod(30*time.Second),  // 心跳间隔（<0 禁用）
    ws.WithWriteQueue(128),             // 开启有界异步写队列，防止慢客户端阻塞广播
    ws.WithSubprotocols("chat.v1"),
    ws.WithCompression(true),
)
```

默认 Origin 校验为 `ws.CheckSameOrigin`（同源策略，防止跨站 WebSocket 劫持 CSWSH；无 `Origin` 头的非浏览器客户端默认放行）。如需全局调整默认配置：

```go
ws.SetDefaultConfig(
    ws.WithCheckOrigin(ws.AllowAllOrigins), // 仅限明确需要跨域的场景
    ws.WithWriteQueue(64),
)
```

---

## 握手前鉴权与条件升级

### 1. 路由中间件 & 必填参数（自动在升级前执行）

中间件和所有普通/必填参数（如 `def.StringReq`）都会在 WebSocket 升级**之前**完成验证，未通过时直接返回普通 HTTP 响应：

```go
api.WS(func(token def.StringReq, c *ws.Conn) {
    // 进入此处时中间件已放行且 token 已校验
    c.Wait()
}, "/ws/secure").SetMiddleware(authMiddleware)
```

### 2. 手动条件升级（`*ws.Upgrader`）

当需要在 handler 内根据业务结果决定是否升级（例如返回 HTTP 403/404 或自定义响应头）时，注入 `*ws.Upgrader`：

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

| 方法 | 说明 |
|------|------|
| `ReceiveMessage(f func(ws.Message) error)` | 阻塞式消息接收循环（自动 recover panic，退出自动 `Close`） |
| `Receive(f func(int, []byte))` | 兼容版阻塞接收循环（自动 recover panic，退出自动 `Close`） |
| `Wait()` | 纯推送场景的阻塞读泵，实时处理 Pong/Close 帧防止僵尸连接 |
| `ReadMessage() (ws.Message, error)` / `ReadJSON(v any) error` | 读取单条消息 / JSON |
| `SendText(string) error` | 发送文本帧（带写超时） |
| `SendBinary([]byte) error` | 发送二进制帧（带写超时） |
| `SendJSON(any) error` / `WriteJSON(any) error` | 锁外序列化并发送 JSON 文本帧 |
| `Send(any) error` | 使用 `def.Serialize` 序列化发送（不会 panic） |
| `Read([]byte)` / `Write([]byte)` | `io.ReadWriter` 兼容接口 |
| `Context() context.Context` / `Done() <-chan struct{}` | 连接关闭时取消/关闭 |
| `Set(k, v)` / `Get(k)` / `GetString(k)` / `Delete(k)` | 连接级并发安全 KV 元数据 |
| `OnClose(func())` / `OnError(func(error))` | 生命周期钩子（支持多监听器） |
| `ID()` / `Request()` / `RemoteAddr()` / `Subprotocol()` | 连接标识与握手元信息 |
| `Close()` / `CloseWith(code, reason)` | 幂等优雅关闭 |

---

## 群组管理与广播（`ws.Hub`）

使用可实例化的 `ws.Hub` 管理用户多端连接、房间和广播（广播时只序列化一次）：

```go
var chatHub = ws.NewHub(
    ws.WithHubMaxConns(10000),
    ws.WithMaxConnsPerKey(1, ws.ReplaceOldest), // 单端登录，新连接自动踢掉旧连接
)

api.WS(func(room, userId string, c *ws.Conn) {
    _ = chatHub.Register(userId, c)
    _ = chatHub.Join(room, c)
    // 连接关闭时会自动从 Hub 和所有已加入的房间中摘除

    c.ReceiveMessage(func(msg ws.Message) error {
        chatHub.BroadcastRoom(room, map[string]string{
            "from": userId,
            "text": msg.Text(),
        }, c) // 排除发送者自己
        return nil
    })
}, "/ws/chat/<room>")

// 在任意业务位置定向推送或广播
chatHub.SendTo("user_123", map[string]string{"notice": "new message"})
chatHub.BroadcastRoom("lobby", "server announcement")
```

### 兼容旧连接池 API

原有的 `c.SetWsLabel("user_123")` 与 `ws.GetCtx("user_123")` 依然保留，底层由唯一键 `DefaultHub()` 驱动。

---

## 泛型事件路由器（`ws.Router`）

针对常见的 JSON 信封协议（默认 `{"type": "...", "data": ...}`），可使用泛型 `ws.On[T]` 消除手动拆包样板代码：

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

## 连接数限制与优雅停机

```go
ws.SetMaxConnections(10000) // 限制全局活跃连接总数，超出时在握手阶段返回 503

// 服务退出时优雅关闭全部活跃 WebSocket 连接（发送 CloseGoingAway）
ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
defer cancel()
_ = ws.Shutdown(ctx)
```
