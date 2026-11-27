# gRPC 桥接调用（ApiBridge）

`go.aew.app/api.v1/grpc` 提供了内置的通用 gRPC 桥接能力：服务端无需改写已有 HTTP Handler，即可将已注册的 HTTP API 直接暴露为 gRPC 服务；其他 Go 或跨语言项目可以通过 gRPC 直接调用这些 HTTP API 方法，服务端在**进程内纯内存**调度（不走本地 TCP 回环），100% 复用路由匹配、DWARF 参数绑定、中间件、方法代理（含缓存）与错误恢复机制。

## 协议定义

通用 Protobuf 定义位于 [grpc/pb/api_bridge.proto](../../grpc/pb/api_bridge.proto)：

- `ApiBridge.Invoke(ApiRequest) returns (ApiResponse)`：标准请求/响应调用，覆盖常规 REST/JSON 接口。
- `ApiBridge.InvokeStream(stream StreamRequestChunk) returns (stream StreamResponseChunk)`：双向流式调用，适合大文件上传（`multipart.Reader`）与流式下载（`api.NewStream`），避免全量缓冲到内存。

其他语言（Java、Python、Node.js、Rust 等）可直接复用 `api_bridge.proto` 生成客户端代码。

---

## 服务端接入

先照常注册 HTTP API 路由，然后按需选择以下任意一种启动方式：

### 方式 1：独立 gRPC 端口（推荐微服务内部通信）

```go
package main

import (
	"log"

	"go.aew.app/api.v1"
	apigrpc "go.aew.app/api.v1/grpc"
)

func main() {
	api.GET(func(id string, detail bool) any {
		return map[string]any{"id": id, "detail": detail}
	}, "/user/<id>")

	api.POST(func(body struct{ Name string }) any {
		return body
	}, "/user")

	// 同时提供 HTTP 与独立 gRPC 端口
	go func() {
		if err := apigrpc.StartService(":9090"); err != nil {
			log.Fatal(err)
		}
	}()

	log.Fatal(api.StartService(api.WithListen(":8080")))
}
```

### 方式 2：挂载到已有的 `*grpc.Server`

如果服务本身已经有 `grpc.Server`（含自定义拦截器、健康检查、TLS 凭证等），直接注册即可：

```go
gs := grpc.NewServer(
	grpc.UnaryInterceptor(myAuthInterceptor),
)
apigrpc.Register(gs,
	// 可选：将 gRPC incoming metadata 中的鉴权/链路头自动透传为 HTTP Header
	apigrpc.WithForwardMetadata("authorization", "x-request-id"),
)
```

### 方式 3：同端口混合服务（HTTP + gRPC 共用同一端口）

利用 HTTP/2（明文支持 h2c，TLS 自动启用 ALPN `h2`）按 `Content-Type: application/grpc` 自动分流：

```go
// 一键同端口启动 HTTP + gRPC
log.Fatal(apigrpc.StartHybridService(":8080"))

// 或手动组装到自定义 http.Server
gs := apigrpc.NewGRPCServer()
srv := &http.Server{
	Addr:    ":8080",
	Handler: apigrpc.NewHybridHandler(api.Handler(), gs),
}
```

---

## 其他项目调用（Go Client SDK）

调用方项目只需引入 `go.aew.app/api.v1/grpc`（不会触发服务端 `kit/core` 初始化，也不需要 DWARF 调试信息或服务端业务代码）：

```go
package main

import (
	"context"
	"errors"
	"fmt"
	"log"

	apigrpc "go.aew.app/api.v1/grpc"
)

type User struct {
	ID     string `json:"id"`
	Detail bool   `json:"detail"`
}

func main() {
	client, err := apigrpc.DialInsecure("127.0.0.1:9090")
	if err != nil {
		log.Fatal(err)
	}
	defer client.Close()

	ctx := context.Background()

	// 1. 强类型 GET 调用（路径参数 + Query + Header）
	user, err := apigrpc.Get[User](ctx, client, "/user/123",
		apigrpc.WithQuery("detail", "true"),
		apigrpc.WithHeader("Authorization", "Bearer token"),
	)
	if err != nil {
		var httpErr *apigrpc.HTTPError
		if errors.As(err, &httpErr) {
			log.Fatalf("HTTP %d: %s", httpErr.StatusCode, httpErr.String())
		}
		log.Fatal(err)
	}
	fmt.Printf("user: %+v\n", user)

	// 2. POST JSON Body
	created, err := apigrpc.Post[map[string]any](ctx, client, "/user", map[string]string{
		"Name": "alice",
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("created: %+v\n", created)

	// 3. 底层调用（直接拿原始状态码、Header、Cookie 和 Body）
	rawResp, err := client.Do(ctx, "GET", "/user/123")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(rawResp.StatusCode, rawResp.String())
}
```

### 流式上传与下载（`DoStream`）

对于 `api.NewStream` 文件下载或 `multipart.Reader` 文件上传，使用 `DoStream` 走双向流 RPC：

```go
// 流式下载
resp, err := client.DoStream(ctx, "GET", "/download", nil)
if err != nil {
	log.Fatal(err)
}
defer resp.Body.Close()
_, _ = io.Copy(dstFile, resp.Body)

// 流式上传
upResp, err := client.DoStream(ctx, "POST", "/upload", fileReader,
	apigrpc.WithContentType(contentType),
)
if err != nil {
	log.Fatal(err)
}
defer upResp.Body.Close()
```

---

## 注意事项

- **WebSocket 接口**（参数包含 `*ws.WSCtx`）依赖底层 TCP `http.Hijacker`，不支持通过 gRPC 桥接调用。
- **元数据透传优先级**：开启 `WithForwardMetadata` 或 `WithForwardAllMetadata(true)` 时，客户端通过 `WithHeader` 显式传入的 HTTP Header 优先于 gRPC metadata。
- **超时与取消**：客户端 `context.Context` 的超时和取消会自动传递到服务端 Handler 的 `*http.Request.Context()`。
