package ws

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// newTestPair spins up an in-process httptest WebSocket server and returns
// both the server-side *Conn and the client-side *websocket.Conn.
func newTestPair(t *testing.T, opts ...Option) (serverConn *Conn, clientConn *websocket.Conn, cleanup func()) {
	t.Helper()
	gotConn := make(chan *Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up := NewUpgrader(w, r, BuildConfig(opts...), nil)
		c, err := up.Upgrade(nil)
		if err != nil {
			t.Errorf("upgrade failed: %v", err)
			return
		}
		gotConn <- c
	}))

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	cli, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		srv.Close()
		t.Fatalf("dial failed: %v", err)
	}

	var sc *Conn
	select {
	case sc = <-gotConn:
	case <-time.After(3 * time.Second):
		cli.Close()
		srv.Close()
		t.Fatal("timed out waiting for server Conn")
	}

	return sc, cli, func() {
		_ = sc.Close()
		_ = cli.Close()
		srv.Close()
	}
}

func TestOriginCheckers(t *testing.T) {
	req := func(host, origin string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "http://"+host+"/ws", nil)
		r.Host = host
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		return r
	}

	if !CheckSameOrigin(req("example.com", "")) {
		t.Error("CheckSameOrigin should allow missing Origin")
	}
	if !CheckSameOrigin(req("example.com:8080", "http://example.com:8080")) {
		t.Error("CheckSameOrigin should allow matching host")
	}
	if CheckSameOrigin(req("example.com", "https://evil.com")) {
		t.Error("CheckSameOrigin should reject cross-origin")
	}

	allow := AllowOrigins("https://app.example.com/", "http://localhost:3000")
	if !allow(req("api.example.com", "https://app.example.com")) {
		t.Error("AllowOrigins should permit listed origin")
	}
	if allow(req("api.example.com", "https://evil.com")) {
		t.Error("AllowOrigins should reject unlisted origin")
	}
	if !AllowOrigins("*")(req("api.example.com", "https://anything.test")) {
		t.Error("AllowOrigins('*') should allow all")
	}
}

func TestConnSendReceiveAndSafeEncode(t *testing.T) {
	sc, cli, cleanup := newTestPair(t, WithWriteWait(2*time.Second))
	defer cleanup()

	sc.Set("user", "alice")
	if got := sc.GetString("user"); got != "alice" {
		t.Fatalf("GetString(user) = %q, want alice", got)
	}

	// Send must return an error instead of panicking on unmarshalable values.
	if err := sc.Send(make(chan int)); err == nil {
		t.Fatal("Send(chan int) expected error, got nil")
	}
	if err := sc.Send(nil); err == nil {
		t.Fatal("Send(nil) expected error, got nil")
	}

	if err := sc.SendText("hello"); err != nil {
		t.Fatalf("SendText: %v", err)
	}
	_ = cli.SetReadDeadline(time.Now().Add(2 * time.Second))
	mt, data, err := cli.ReadMessage()
	if err != nil {
		t.Fatalf("client ReadMessage: %v", err)
	}
	if mt != TextMessage || string(data) != "hello" {
		t.Fatalf("got (%d, %q), want (TextMessage, \"hello\")", mt, data)
	}

	if err := sc.SendJSON(map[string]int{"n": 42}); err != nil {
		t.Fatalf("SendJSON: %v", err)
	}
	mt, data, err = cli.ReadMessage()
	if err != nil {
		t.Fatalf("client ReadMessage JSON: %v", err)
	}
	if mt != TextMessage || string(data) != `{"n":42}` {
		t.Fatalf("got (%d, %q), want JSON", mt, data)
	}

	if err := sc.SendBinary([]byte{0x01, 0x02}); err != nil {
		t.Fatalf("SendBinary: %v", err)
	}
	mt, data, err = cli.ReadMessage()
	if err != nil {
		t.Fatalf("client ReadMessage binary: %v", err)
	}
	if mt != BinaryMessage || len(data) != 2 || data[0] != 1 || data[1] != 2 {
		t.Fatalf("unexpected binary message: (%d, %v)", mt, data)
	}
}

func TestConnAsyncWriteQueueAndConcurrentSend(t *testing.T) {
	sc, cli, cleanup := newTestPair(t, WithWriteQueue(64), WithPingPeriod(-1))
	defer cleanup()

	const total = 40
	var wg sync.WaitGroup
	for i := 0; i < total; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			if err := sc.SendJSON(map[string]int{"i": n}); err != nil {
				t.Errorf("concurrent SendJSON(%d): %v", n, err)
			}
		}(i)
	}
	wg.Wait()

	_ = cli.SetReadDeadline(time.Now().Add(3 * time.Second))
	received := 0
	for received < total {
		_, _, err := cli.ReadMessage()
		if err != nil {
			t.Fatalf("read %d/%d failed: %v", received, total, err)
		}
		received++
	}
}

func TestConnReceivePanicRecovery(t *testing.T) {
	sc, cli, cleanup := newTestPair(t, WithPingPeriod(-1))
	defer cleanup()

	errCh := make(chan error, 1)
	sc.OnError(func(err error) {
		select {
		case errCh <- err:
		default:
		}
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		sc.Receive(func(mt int, p []byte) {
			panic("boom in callback")
		})
	}()

	if err := cli.WriteMessage(TextMessage, []byte("trigger")); err != nil {
		t.Fatalf("client write: %v", err)
	}

	select {
	case err := <-errCh:
		if !strings.Contains(err.Error(), "boom in callback") {
			t.Fatalf("unexpected error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("expected OnError to receive recovered panic")
	}

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Receive did not exit after panic")
	}

	if !sc.IsClosed() {
		t.Fatal("connection should be closed after callback panic")
	}
}

func TestConnWaitDetectsClientClose(t *testing.T) {
	sc, cli, cleanup := newTestPair(t, WithPingPeriod(-1))
	defer cleanup()

	closed := make(chan struct{})
	sc.OnClose(func() { close(closed) })

	go sc.Wait()

	_ = cli.WriteControl(websocket.CloseMessage,
		websocket.FormatCloseMessage(CloseNormalClosure, "bye"),
		time.Now().Add(time.Second))
	_ = cli.Close()

	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("Wait did not detect client close promptly")
	}

	select {
	case <-sc.Context().Done():
	default:
		t.Fatal("Context should be canceled after close")
	}
}

func TestHubMultiDeviceRoomsReplaceAndBroadcast(t *testing.T) {
	hub := NewHub(WithMaxConnsPerKey(2, ReplaceOldest))

	sc1, cli1, clean1 := newTestPair(t, WithPingPeriod(-1))
	defer clean1()
	sc2, cli2, clean2 := newTestPair(t, WithPingPeriod(-1))
	defer clean2()
	sc3, cli3, clean3 := newTestPair(t, WithPingPeriod(-1))
	defer clean3()

	if err := hub.Register("user1", sc1); err != nil {
		t.Fatalf("Register sc1: %v", err)
	}
	if err := hub.Register("user1", sc2); err != nil {
		t.Fatalf("Register sc2: %v", err)
	}
	if got := len(hub.Get("user1")); got != 2 {
		t.Fatalf("len(Get(user1)) = %d, want 2", got)
	}

	// Registering 3rd device should evict and close sc1 (ReplaceOldest).
	if err := hub.Register("user1", sc3); err != nil {
		t.Fatalf("Register sc3: %v", err)
	}
	if !sc1.IsClosed() {
		t.Fatal("expected sc1 to be closed when evicted")
	}
	if got := len(hub.Get("user1")); got != 2 {
		t.Fatalf("len(Get(user1)) after eviction = %d, want 2", got)
	}

	// Join room and broadcast excluding sc2.
	if err := hub.Join("roomA", sc2); err != nil {
		t.Fatalf("Join sc2: %v", err)
	}
	if err := hub.Join("roomA", sc3); err != nil {
		t.Fatalf("Join sc3: %v", err)
	}
	if hub.RoomSize("roomA") != 2 {
		t.Fatalf("RoomSize(roomA) = %d, want 2", hub.RoomSize("roomA"))
	}

	sent := hub.BroadcastRoom("roomA", map[string]string{"msg": "hi"}, sc2)
	if sent != 1 {
		t.Fatalf("BroadcastRoom sent = %d, want 1", sent)
	}

	_ = cli3.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, body, err := cli3.ReadMessage()
	if err != nil {
		t.Fatalf("cli3 read: %v", err)
	}
	if string(body) != `{"msg":"hi"}` {
		t.Fatalf("cli3 got %q, want JSON", body)
	}

	// Closing sc3 automatically unregisters it from hub and roomA.
	_ = sc3.Close()
	if hub.RoomSize("roomA") != 1 {
		t.Fatalf("RoomSize after sc3 close = %d, want 1", hub.RoomSize("roomA"))
	}

	// Verify cli1 observed closure.
	_ = cli1.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := cli1.ReadMessage(); err == nil {
		t.Fatal("expected cli1 read error after eviction")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := hub.Shutdown(ctx); err != nil {
		t.Fatalf("hub.Shutdown: %v", err)
	}
	if hub.Len() != 0 {
		t.Fatalf("hub.Len() after Shutdown = %d, want 0", hub.Len())
	}
	_ = cli2
}

func TestHubRejectPolicyAndAtomicRelabel(t *testing.T) {
	hub := NewHub(WithMaxConnsPerKey(1, ReplaceReject))
	sc1, _, clean1 := newTestPair(t, WithPingPeriod(-1))
	defer clean1()
	sc2, _, clean2 := newTestPair(t, WithPingPeriod(-1))
	defer clean2()

	if err := hub.Register("a", sc1); err != nil {
		t.Fatalf("register a: %v", err)
	}
	if err := hub.Register("b", sc2); err != nil {
		t.Fatalf("register b: %v", err)
	}
	// Attempting to move sc2 onto already-occupied key "a" must fail AND keep sc2 under "b".
	if err := hub.Register("a", sc2); !errors.Is(err, ErrKeyLimitReached) {
		t.Fatalf("expected ErrKeyLimitReached, got %v", err)
	}
	if hub.GetOne("b") != sc2 {
		t.Fatal("sc2 lost its original key 'b' after failed Register")
	}
}

func TestRouterTypedDispatchAndErrorHandler(t *testing.T) {
	type chatMsg struct {
		Text string `json:"text"`
	}

	var errCount atomic.Int32
	router := NewRouter(
		WithRouterErrorHandler(func(c *Conn, event string, err error) {
			errCount.Add(1)
			_ = c.SendJSON(map[string]string{"error": err.Error()})
		}),
	)

	On(router, "chat", func(c *Conn, msg chatMsg) error {
		return c.SendJSON(map[string]string{"echo": msg.Text})
	})
	On(router, "ping", func(c *Conn, _ struct{}) error {
		return c.SendText("pong")
	})

	sc, cli, cleanup := newTestPair(t, WithPingPeriod(-1))
	defer cleanup()

	go router.Serve(sc)

	// 1. Typed event
	if err := cli.WriteJSON(map[string]any{"type": "chat", "data": map[string]string{"text": "hello"}}); err != nil {
		t.Fatal(err)
	}
	_ = cli.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, msg, err := cli.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]string
	if err := json.Unmarshal(msg, &out); err != nil || out["echo"] != "hello" {
		t.Fatalf("unexpected chat reply: %s", msg)
	}

	// 2. Empty data payload for struct{}
	if err := cli.WriteJSON(map[string]any{"type": "ping"}); err != nil {
		t.Fatal(err)
	}
	_, msg, err = cli.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if string(msg) != "pong" {
		t.Fatalf("ping reply = %q, want pong", msg)
	}

	// 3. Unknown event handled via WithRouterErrorHandler without closing connection
	if err := cli.WriteJSON(map[string]any{"type": "unknown"}); err != nil {
		t.Fatal(err)
	}
	_, msg, err = cli.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(msg), "unknown event") || errCount.Load() != 1 {
		t.Fatalf("unexpected error reply=%s errCount=%d", msg, errCount.Load())
	}
}
