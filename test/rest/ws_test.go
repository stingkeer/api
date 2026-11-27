package rest

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"go.aew.app/api.v1"
	"go.aew.app/api.v1/def"
	"go.aew.app/api.v1/kit/ws"
	"go.aew.app/api.v1/test/r"
)

// dialWs connects a real websocket client to the embedded test server.
func dialWs(t *testing.T, path string) *websocket.Conn {
	t.Helper()
	c, _, err := websocket.DefaultDialer.Dial(r.WSURL(path), nil)
	if err != nil {
		t.Fatalf("dial %s: %v", path, err)
	}
	return c
}

func TestWS(t *testing.T) {
	r.Test(t, func() def.Option {
		return api.GET(func(w *ws.WSCtx) {
			w.Receive(func(messageType int, p []byte) {
				_ = w.Send(string(p))
			})
		}, "/ws-echo")
	})

	c := dialWs(t, "/ws-echo")
	defer c.Close()

	if err := c.WriteMessage(websocket.TextMessage, []byte("ping")); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, msg, err := c.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(msg)); got != `ping` {
		t.Errorf("echo: expect %q but %q", `ping`, got)
	}
}

func TestNOPendingWS(t *testing.T) {
	registered := make(chan struct{})
	r.Test(t, func() def.Option {
		return api.GET(func(w *ws.WSCtx) {
			if err := w.SetWsLabel("id"); err != nil {
				t.Errorf("SetWsLabel: %v", err)
			}
			close(registered)
		}, "/ws-idle")
	})

	c := dialWs(t, "/ws-idle")
	defer func() {
		if ctx := ws.GetCtx("id"); ctx != nil {
			_ = ctx.Close()
		}
		_ = c.Close()
	}()

	select {
	case <-registered:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not run within 5s")
	}
	if ws.GetCtx("id") == nil {
		t.Error("GetCtx(\"id\") = nil after SetWsLabel")
	}
}

func TestBlockIO(t *testing.T) {
	r.Test(t, func() def.Option {
		return api.GET(func(w *ws.WSCtx) {
			w.Receive(func(messageType int, p []byte) {
				if string(p) == "hello" {
					_ = w.Send(map[string]string{"aaa": "bbbb"})
				}
			})
		}, "/ws-block")
	})

	c := dialWs(t, "/ws-block")
	defer c.Close()

	if err := c.WriteMessage(websocket.TextMessage, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, msg, err := c.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(msg)); got != `{"aaa":"bbbb"}` {
		t.Errorf("block io: expect %s but %s", `{"aaa":"bbbb"}`, got)
	}
}

func TestPanic(t *testing.T) {
	r.Test(t, func() def.Option {
		return api.GET(func(w *ws.WSCtx) {
			panic("ws error")
		}, "/ws-panic")
	})

	c := dialWs(t, "/ws-panic")
	defer c.Close()

	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, _, err := c.ReadMessage(); err == nil {
		t.Error("expect connection closed after handler panic, but read succeeded")
	}
}

func TestWSFirstClassRouteAndPathParams(t *testing.T) {
	r.Test(t, func() def.Option {
		return api.WS(func(room string, c *ws.Conn) {
			c.ReceiveMessage(func(msg ws.Message) error {
				return c.SendText(room + ":" + msg.Text())
			})
		}, "/ws/chat/<room>", ws.WithAllowedOrigins("https://trusted.example.com"))
	})

	// 1. Cross-origin rejected with 403 before handler executes.
	badHeaders := http.Header{"Origin": []string{"https://evil.example.com"}}
	_, resp, err := websocket.DefaultDialer.Dial(r.WSURL("/ws/chat/lobby"), badHeaders)
	if err == nil {
		t.Fatal("expected cross-origin dial to fail")
	}
	if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for rejected Origin, got %v", resp)
	}

	// 2. Trusted origin succeeds and binds <room>.
	goodHeaders := http.Header{"Origin": []string{"https://trusted.example.com"}}
	c, _, err := websocket.DefaultDialer.Dial(r.WSURL("/ws/chat/lobby"), goodHeaders)
	if err != nil {
		t.Fatalf("trusted origin dial failed: %v", err)
	}
	defer c.Close()

	if err := c.WriteMessage(ws.TextMessage, []byte("hi")); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, msg, err := c.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if string(msg) != "lobby:hi" {
		t.Fatalf("got %q, want lobby:hi", msg)
	}
}

func TestWSNonUpgradeReturns426(t *testing.T) {
	cli := r.Test(t, func() def.Option {
		return api.WS(func(c *ws.Conn) {
			t.Error("handler must not be invoked on plain HTTP request")
		}, "/ws-only")
	})

	cli.DoRequestNobody(func(resp *r.Response) {
		resp.AssertStatus(http.StatusUpgradeRequired)
		resp.AssertHeader("Upgrade", "websocket")
	})
}

func TestWSMiddlewareRejectionNotSwallowed(t *testing.T) {
	r.Test(t, func() def.Option {
		return api.WS(func(c *ws.Conn) {
			t.Error("handler must not run when middleware rejects")
		}, "/ws-auth").SetMiddleware(func(req *http.Request) any {
			if req.Header.Get("X-Token") != "secret" {
				return api.NewResp(map[string]string{"error": "unauthorized"}).SetCode(http.StatusUnauthorized)
			}
			return nil
		})
	})

	_, resp, err := websocket.DefaultDialer.Dial(r.WSURL("/ws-auth"), nil)
	if err == nil {
		t.Fatal("expected unauthorized dial to fail")
	}
	if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 Unauthorized from middleware, got %v", resp)
	}
}

func TestWSDeferredParamValidationBeforeUpgrade(t *testing.T) {
	r.Test(t, func() def.Option {
		// Intentionally put *ws.Conn BEFORE required parameter to verify deferred binding.
		return api.WS(func(c *ws.Conn, token def.StringReq) {
			_ = c.SendText(token.String())
			_ = c.Close()
		}, "/ws-req-order")
	})

	// Missing required token must fail with HTTP 500 BEFORE upgrading to 101.
	_, resp, err := websocket.DefaultDialer.Dial(r.WSURL("/ws-req-order"), nil)
	if err == nil {
		t.Fatal("expected dial without required token to fail")
	}
	if resp == nil || resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("expected HTTP 500 before upgrade, got %v", resp)
	}

	// With required token, upgrade succeeds.
	c := dialWs(t, "/ws-req-order?token=abc")
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, msg, err := c.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if string(msg) != "abc" {
		t.Fatalf("got %q, want abc", msg)
	}
}

func TestWSManualUpgraderConditionalReject(t *testing.T) {
	r.Test(t, func() def.Option {
		return api.WS(func(room string, up *ws.Upgrader) any {
			if room != "open" {
				return api.NewResp(map[string]string{"error": "room not found"}).SetCode(http.StatusNotFound)
			}
			conn, err := up.Upgrade(nil)
			if err != nil {
				return nil
			}
			_ = conn.SendText("welcome")
			_ = conn.Close()
			return nil
		}, "/ws-manual/<room>")
	})

	// Rejected before upgrade -> real HTTP 404.
	_, resp, err := websocket.DefaultDialer.Dial(r.WSURL("/ws-manual/closed"), nil)
	if err == nil {
		t.Fatal("expected 404 dial failure")
	}
	if resp == nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected HTTP 404, got %v", resp)
	}

	// Accepted -> upgrades cleanly.
	c := dialWs(t, "/ws-manual/open")
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, msg, err := c.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if string(msg) != "welcome" {
		t.Fatalf("got %q, want welcome", msg)
	}
}
