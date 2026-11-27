package apigrpc_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/test/bufconn"

	"go.aew.app/api.v1"
	"go.aew.app/api.v1/def"
	apigrpc "go.aew.app/api.v1/grpc"
)

func startBufconnClient(t *testing.T, opts ...apigrpc.ServerOption) *apigrpc.Client {
	t.Helper()
	t.Setenv("API_TEST", "1")

	lis := bufconn.Listen(1024 * 1024)
	gs := apigrpc.NewGRPCServer(opts...)
	go func() {
		_ = gs.Serve(lis)
	}()
	t.Cleanup(func() {
		gs.GracefulStop()
		_ = lis.Close()
	})

	conn, err := grpc.NewClient(
		"passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("dial bufconn: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	return apigrpc.NewClient(conn)
}

func TestUnaryQueryPathAndMethods(t *testing.T) {
	client := startBufconnClient(t)

	// GET with query param returning string
	api.GET(func(name string) any {
		return "hello " + name
	}, "/grpc-hello")

	// GET with path parameters
	api.GET(func(id string, role string, verbose bool) any {
		return map[string]any{
			"id":      id,
			"role":    role,
			"verbose": verbose,
		}
	}, "/grpc-users/<id>/roles/<role>")

	// POST with JSON struct body
	type createReq struct {
		Name string `json:"name"`
		Age  int    `json:"age"`
	}
	type createResp struct {
		ID   string `json:"id"`
		Name string `json:"name"`
		Age  int    `json:"age"`
	}
	api.POST(func(body createReq) any {
		return createResp{ID: "u-1", Name: body.Name, Age: body.Age}
	}, "/grpc-users")

	// PUT / PATCH / DELETE
	api.PUT(func(id string, body createReq) any {
		return map[string]any{"op": "put", "id": id, "name": body.Name}
	}, "/grpc-put/<id>")
	api.PATCH(func(id string, body string) any {
		return "patch:" + id + ":" + body
	}, "/grpc-patch/<id>")
	api.DELETE(func(id string) any {
		return map[string]string{"deleted": id}
	}, "/grpc-delete/<id>")

	ctx := context.Background()

	// 1. GET returning raw string
	greeting, err := apigrpc.Get[string](ctx, client, "/grpc-hello", apigrpc.WithQuery("name", "world"))
	if err != nil {
		t.Fatalf("GET /grpc-hello: %v", err)
	}
	if greeting != "hello world" {
		t.Fatalf("want %q, got %q", "hello world", greeting)
	}

	// 2. GET with path + query params (merged with path raw query)
	gotUser, err := apigrpc.Get[map[string]any](ctx, client, "/grpc-users/42/roles/admin?verbose=true")
	if err != nil {
		t.Fatalf("GET path params: %v", err)
	}
	if gotUser["id"] != "42" || gotUser["role"] != "admin" || gotUser["verbose"] != true {
		t.Fatalf("unexpected user response: %#v", gotUser)
	}

	// 3. POST JSON struct
	created, err := apigrpc.Post[createResp](ctx, client, "/grpc-users", createReq{Name: "alice", Age: 30})
	if err != nil {
		t.Fatalf("POST /grpc-users: %v", err)
	}
	if created.ID != "u-1" || created.Name != "alice" || created.Age != 30 {
		t.Fatalf("unexpected created resp: %+v", created)
	}

	// 4. PUT / PATCH / DELETE
	putResp, err := apigrpc.Put[map[string]any](ctx, client, "/grpc-put/9", createReq{Name: "bob"})
	if err != nil || putResp["op"] != "put" || putResp["id"] != "9" || putResp["name"] != "bob" {
		t.Fatalf("PUT failed: resp=%#v err=%v", putResp, err)
	}
	patchResp, err := apigrpc.Patch[string](ctx, client, "/grpc-patch/9", "raw-payload")
	if err != nil || patchResp != "patch:9:raw-payload" {
		t.Fatalf("PATCH failed: resp=%q err=%v", patchResp, err)
	}
	delResp, err := apigrpc.Delete[map[string]string](ctx, client, "/grpc-delete/9")
	if err != nil || delResp["deleted"] != "9" {
		t.Fatalf("DELETE failed: resp=%#v err=%v", delResp, err)
	}
}

func TestConcurrentPathParamsOverGRPC(t *testing.T) {
	client := startBufconnClient(t)

	api.GET(func(id string, item string) any {
		return map[string]string{"id": id, "item": item}
	}, "/grpc-concurrent/<id>/<item>")

	const workers = 16
	const iters = 25
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		w := w
		go func() {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				wantID := fmt.Sprintf("w%d", w)
				wantItem := fmt.Sprintf("i%d", i)
				got, err := apigrpc.Get[map[string]string](
					context.Background(),
					client,
					fmt.Sprintf("/grpc-concurrent/%s/%s", wantID, wantItem),
				)
				if err != nil {
					t.Errorf("call failed: %v", err)
					return
				}
				if got["id"] != wantID || got["item"] != wantItem {
					t.Errorf("path param mismatch: want (%s,%s), got (%s,%s)", wantID, wantItem, got["id"], got["item"])
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestHeadersCookiesAndMetadataForwarding(t *testing.T) {
	client := startBufconnClient(
		t,
		apigrpc.WithForwardMetadata("authorization", "x-trace-id"),
	)

	api.GET(func(h def.Header) any {
		h.Add("X-Server-Reply", "ok")
		h.SetCookie(&http.Cookie{Name: "sid", Value: "abc123", Path: "/"})
		c, _ := h.Cookie("client_c")
		cookieVal := ""
		if c != nil {
			cookieVal = c.Value
		}
		return map[string]string{
			"auth":   h.Get("Authorization"),
			"trace":  h.Get("X-Trace-Id"),
			"custom": h.Get("X-Custom"),
			"cookie": cookieVal,
		}
	}, "/grpc-headers")

	ctx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs(
		"authorization", "Bearer md-token",
		"x-trace-id", "trace-from-md",
		"x-ignored", "should-not-forward",
	))

	resp, err := client.Do(ctx, http.MethodGet, "/grpc-headers",
		apigrpc.WithHeader("X-Trace-Id", "explicit-trace"),
		apigrpc.WithHeader("X-Custom", "custom-val"),
		apigrpc.WithCookie(&http.Cookie{Name: "client_c", Value: "yum"}),
	)
	if err != nil {
		t.Fatalf("Do /grpc-headers: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200, got %d (%s)", resp.StatusCode, resp.String())
	}
	if resp.Header("X-Server-Reply") != "ok" {
		t.Fatalf("expected X-Server-Reply=ok, got %q", resp.Header("X-Server-Reply"))
	}
	cookies := resp.Cookies()
	if len(cookies) != 1 || cookies[0].Name != "sid" || cookies[0].Value != "abc123" {
		t.Fatalf("unexpected cookies: %+v", cookies)
	}

	var got map[string]string
	if err := resp.JSON(&got); err != nil {
		t.Fatalf("decode json: %v", err)
	}
	if got["auth"] != "Bearer md-token" {
		t.Fatalf("forwarded metadata authorization mismatch: %q", got["auth"])
	}
	// Explicit ApiRequest header takes precedence over forwarded metadata.
	if got["trace"] != "explicit-trace" {
		t.Fatalf("explicit header should override metadata: got %q", got["trace"])
	}
	if got["custom"] != "custom-val" || got["cookie"] != "yum" {
		t.Fatalf("unexpected header/cookie values: %#v", got)
	}
}

func TestMiddlewareErrorsAndCustomStatus(t *testing.T) {
	client := startBufconnClient(t)

	// Route with middleware short-circuiting unauthorized requests
	api.GET(func() any {
		return map[string]string{"secret": "42"}
	}, "/grpc-protected").SetMiddleware(func(req *http.Request) any {
		if req.Header.Get("X-API-Key") != "valid" {
			return api.NewResp(map[string]string{"error": "unauthorized"}).SetCode(http.StatusUnauthorized)
		}
		return nil
	})

	// Route with required parameter
	api.GET(func(name def.StringReq) any {
		return name.String()
	}, "/grpc-required")

	// Route that panics
	api.GET(func() any {
		panic("boom")
	}, "/grpc-panic")

	ctx := context.Background()

	// 1. Middleware rejects -> HTTPError 401
	_, err := apigrpc.Get[map[string]string](ctx, client, "/grpc-protected")
	var httpErr *apigrpc.HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 HTTPError, got %v", err)
	}

	// 2. Middleware allows -> 200
	okResp, err := apigrpc.Get[map[string]string](ctx, client, "/grpc-protected", apigrpc.WithHeader("X-API-Key", "valid"))
	if err != nil || okResp["secret"] != "42" {
		t.Fatalf("expected 200 secret=42, got resp=%#v err=%v", okResp, err)
	}

	// 3. Missing required param -> HTTPError 500 with def.Error body
	_, err = apigrpc.Get[string](ctx, client, "/grpc-required")
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusInternalServerError {
		t.Fatalf("expected 500 HTTPError for missing required param, got %v", err)
	}
	var apiErr def.Error
	if jErr := httpErr.JSON(&apiErr); jErr != nil || apiErr.Code == 0 {
		t.Fatalf("expected def.Error payload, got %q (err=%v)", httpErr.String(), jErr)
	}

	// 4. Panic -> recovered as 500 HTTPError
	_, err = apigrpc.Get[string](ctx, client, "/grpc-panic")
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusInternalServerError {
		t.Fatalf("expected 500 HTTPError for panic, got %v", err)
	}

	// 5. Unknown route -> 404
	_, err = apigrpc.Get[string](ctx, client, "/grpc-does-not-exist")
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 HTTPError, got %v", err)
	}
}

func TestInvokeStreamDownloadAndUpload(t *testing.T) {
	// Use small chunk size to force multi-frame streaming in both directions.
	client := startBufconnClient(t, apigrpc.WithStreamChunkSize(4*1024))

	payload := bytes.Repeat([]byte("0123456789abcdef"), 16*1024) // 256 KiB

	// Streaming download via api.NewStream
	api.GET(func() any {
		return api.NewStream(bytes.NewReader(payload)).SetName("sample.bin")
	}, "/grpc-stream-download")

	// Multipart file upload via multipart.Reader
	api.POST(func(r multipart.Reader) any {
		part, err := r.NextPart()
		if err != nil {
			panic(err)
		}
		data, err := io.ReadAll(part)
		if err != nil {
			panic(err)
		}
		return map[string]any{
			"filename": part.FileName(),
			"size":     len(data),
			"matched":  bytes.Equal(data, payload),
		}
	}, "/grpc-stream-upload")

	ctx := context.Background()

	// 1. Streaming download
	dlResp, err := client.DoStream(ctx, http.MethodGet, "/grpc-stream-download", nil)
	if err != nil {
		t.Fatalf("DoStream download: %v", err)
	}
	defer dlResp.Body.Close()

	if dlResp.StatusCode != http.StatusOK {
		t.Fatalf("download status: want 200, got %d", dlResp.StatusCode)
	}
	gotBytes, err := io.ReadAll(dlResp.Body)
	if err != nil {
		t.Fatalf("read download stream: %v", err)
	}
	if !bytes.Equal(gotBytes, payload) {
		t.Fatalf("download payload mismatch: want %d bytes, got %d bytes", len(payload), len(gotBytes))
	}
	if cd := dlResp.Header("Content-Disposition"); cd == "" {
		t.Fatalf("expected Content-Disposition header on stream download")
	}

	// 2. Streaming multipart upload
	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	fw, err := mw.CreateFormFile("file", "upload.bin")
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	if _, err := fw.Write(payload); err != nil {
		t.Fatalf("write form file: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}

	upResp, err := client.DoStream(
		ctx,
		http.MethodPost,
		"/grpc-stream-upload",
		bytes.NewReader(mpBuf.Bytes()),
		apigrpc.WithContentType(mw.FormDataContentType()),
		apigrpc.WithClientStreamChunkSize(4*1024),
	)
	if err != nil {
		t.Fatalf("DoStream upload: %v", err)
	}
	defer upResp.Body.Close()

	if upResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(upResp.Body)
		t.Fatalf("upload status: want 200, got %d: %s", upResp.StatusCode, string(body))
	}
	upBody, err := io.ReadAll(upResp.Body)
	if err != nil {
		t.Fatalf("read upload response: %v", err)
	}
	var res struct {
		Filename string `json:"filename"`
		Size     int    `json:"size"`
		Matched  bool   `json:"matched"`
	}
	if err := (&apigrpc.Response{Body: upBody}).JSON(&res); err != nil {
		t.Fatalf("decode upload response %q: %v", string(upBody), err)
	}
	if res.Filename != "upload.bin" || res.Size != len(payload) || !res.Matched {
		t.Fatalf("unexpected upload result: %+v", res)
	}
}

func TestContextCancellationPropagation(t *testing.T) {
	client := startBufconnClient(t)

	var canceled atomic.Bool
	done := make(chan struct{})
	api.GET(func(req *http.Request) any {
		defer close(done)
		select {
		case <-req.Context().Done():
			canceled.Store(true)
			return "canceled"
		case <-time.After(3 * time.Second):
			return "timeout"
		}
	}, "/grpc-cancel")

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()

	_, err := apigrpc.Get[string](ctx, client, "/grpc-cancel")
	if err == nil {
		t.Fatalf("expected context deadline exceeded error")
	}

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatalf("handler did not observe context cancellation")
	}
	if !canceled.Load() {
		t.Fatalf("expected handler req.Context() to be canceled")
	}
}

func TestHybridHandlerRouting(t *testing.T) {
	t.Setenv("API_TEST", "1")

	api.GET(func() any {
		return "from-http"
	}, "/grpc-hybrid-check")

	gs := apigrpc.NewGRPCServer()
	t.Cleanup(gs.GracefulStop)

	hybrid := apigrpc.NewHybridHandler(api.Handler(), gs)

	// Regular HTTP/1.1 request is dispatched to api.Handler().
	req := httptest.NewRequest(http.MethodGet, "/grpc-hybrid-check", nil)
	rec := httptest.NewRecorder()
	hybrid.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK || rec.Body.String() != "from-http" {
		t.Fatalf("hybrid HTTP dispatch failed: code=%d body=%q", rec.Code, rec.Body.String())
	}
}
