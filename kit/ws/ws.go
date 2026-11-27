package ws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"go.aew.app/api.v1/def"
	"go.aew.app/api.v1/log"
)

var (
	_ io.ReadWriter = (*Conn)(nil)

	connIDSeq atomic.Uint64
)

// WSCtx is a backwards-compatible alias for Conn.
type WSCtx = Conn

type serializeBox struct {
	s def.Serialize
}

type writeItem struct {
	msgType int
	data    []byte
}

// Conn wraps an upgraded WebSocket connection with safe concurrent writes,
// write deadlines, heartbeat management, context cancellation, metadata storage,
// and lifecycle hooks.
//
// Conn must always be passed by pointer (*ws.Conn), never copied by value.
type Conn struct {
	id         string
	conn       *websocket.Conn
	req        *http.Request
	cfg        Config
	serialize  atomic.Pointer[serializeBox]
	ctx        context.Context
	cancel     context.CancelFunc
	done       chan struct{}
	closeOnce  sync.Once
	closed     atomic.Bool
	peerClosed atomic.Bool
	closeErr   error

	writeMu sync.Mutex
	writeCh chan writeItem
	reader  io.Reader

	meta sync.Map

	hookMu        sync.Mutex
	legacyOnError func(err error)
	onErrors      []func(err error)
	onCloses      []func()

	labelMu sync.Mutex
	label   string
}

// NewConn wraps a raw *websocket.Conn with the given options.
func NewConn(conn *websocket.Conn, req *http.Request, opts ...Option) *Conn {
	return newConnWithConfig(conn, req, BuildConfig(opts...))
}

// NewWSCtx wraps a raw *websocket.Conn using the package default configuration.
// It is kept for backwards compatibility; prefer NewConn or api.WS.
func NewWSCtx(conn *websocket.Conn) *WSCtx {
	return newConnWithConfig(conn, nil, DefaultConfig())
}

func newConnWithConfig(conn *websocket.Conn, req *http.Request, cfg Config) *Conn {
	baseCtx := context.Background()
	if req != nil {
		// Derive from Background rather than req.Context(): net/http cancels
		// req.Context() when ServeHTTP returns, which would prematurely cancel
		// connections whose reader runs in a detached goroutine.
		_ = req
	}
	ctx, cancel := context.WithCancel(baseCtx)
	c := &Conn{
		id:     "ws-" + strconv.FormatUint(connIDSeq.Add(1), 36),
		conn:   conn,
		req:    req,
		cfg:    cfg,
		ctx:    ctx,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	if cfg.Serialize != nil {
		c.serialize.Store(&serializeBox{s: cfg.Serialize})
	}
	if cfg.OnError != nil {
		c.onErrors = append(c.onErrors, func(err error) { cfg.OnError(c, err) })
	}
	if cfg.OnClose != nil {
		c.onCloses = append(c.onCloses, func() { cfg.OnClose(c) })
	}
	if cfg.WriteQueueSize > 0 {
		c.writeCh = make(chan writeItem, cfg.WriteQueueSize)
	}
	c.init()
	globalRegistry.add(c)
	return c
}

func (c *Conn) init() {
	if c.cfg.ReadLimit > 0 {
		c.conn.SetReadLimit(c.cfg.ReadLimit)
	}
	if c.cfg.PongWait > 0 {
		_ = c.conn.SetReadDeadline(time.Now().Add(c.cfg.PongWait))
	}

	c.conn.SetPongHandler(func(string) error {
		if c.cfg.PongWait > 0 {
			_ = c.conn.SetReadDeadline(time.Now().Add(c.cfg.PongWait))
		}
		return nil
	})

	c.conn.SetCloseHandler(func(code int, text string) error {
		log.Debugf("websocket close: id=%s code=%d text=%s", c.id, code, text)
		c.peerClosed.Store(true)
		if c.writeCh == nil {
			c.writeMu.Lock()
			_ = c.conn.WriteControl(websocket.CloseMessage,
				websocket.FormatCloseMessage(code, ""),
				time.Now().Add(c.cfg.effectiveWriteWait()))
			c.writeMu.Unlock()
		} else {
			_ = c.conn.WriteControl(websocket.CloseMessage,
				websocket.FormatCloseMessage(code, ""),
				time.Now().Add(c.cfg.effectiveWriteWait()))
		}
		_ = c.closeInternal(code, text, true)
		return nil
	})

	if c.writeCh != nil {
		go c.writeLoop()
	} else if c.cfg.effectivePingPeriod() > 0 {
		go c.pingLoop()
	}
}

func (c *Conn) pingLoop() {
	period := c.cfg.effectivePingPeriod()
	if period <= 0 {
		return
	}
	ticker := time.NewTicker(period)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if err := c.Ping(); err != nil {
				_ = c.Close()
				return
			}
		case <-c.done:
			return
		}
	}
}

func (c *Conn) writeLoop() {
	period := c.cfg.effectivePingPeriod()
	var ticker *time.Ticker
	var tickCh <-chan time.Time
	if period > 0 {
		ticker = time.NewTicker(period)
		tickCh = ticker.C
		defer ticker.Stop()
	}

	writeWait := c.cfg.effectiveWriteWait()
	for {
		select {
		case item := <-c.writeCh:
			if err := c.conn.SetWriteDeadline(time.Now().Add(writeWait)); err != nil {
				c.emitError(err)
				_ = c.Close()
				return
			}
			if err := c.conn.WriteMessage(item.msgType, item.data); err != nil {
				c.emitError(err)
				_ = c.Close()
				return
			}
		case <-tickCh:
			if err := c.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(writeWait)); err != nil {
				_ = c.Close()
				return
			}
		case <-c.done:
			return
		}
	}
}

// ID returns a unique server-assigned identifier for this connection.
func (c *Conn) ID() string { return c.id }

// Context returns a context that is canceled when the connection closes.
func (c *Conn) Context() context.Context { return c.ctx }

// Done returns a channel that is closed when the connection closes.
func (c *Conn) Done() <-chan struct{} { return c.done }

// IsClosed reports whether Close has been initiated on this connection.
func (c *Conn) IsClosed() bool { return c.closed.Load() }

// Request returns the original HTTP upgrade request, or nil if created via NewWSCtx.
func (c *Conn) Request() *http.Request { return c.req }

// RemoteAddr returns the remote network address of the client.
func (c *Conn) RemoteAddr() string {
	if c.conn == nil {
		return ""
	}
	return c.conn.RemoteAddr().String()
}

// Subprotocol returns the negotiated WebSocket subprotocol, if any.
func (c *Conn) Subprotocol() string {
	if c.conn == nil {
		return ""
	}
	return c.conn.Subprotocol()
}

// RawConn exposes the underlying *gorilla/websocket.Conn for advanced operations.
func (c *Conn) RawConn() *websocket.Conn { return c.conn }

// Set stores a per-connection metadata value.
func (c *Conn) Set(key string, val any) { c.meta.Store(key, val) }

// Get retrieves a per-connection metadata value.
func (c *Conn) Get(key string) (any, bool) { return c.meta.Load(key) }

// GetString retrieves a per-connection string metadata value, or "".
func (c *Conn) GetString(key string) string {
	v, ok := c.meta.Load(key)
	if !ok {
		return ""
	}
	s, _ := v.(string)
	return s
}

// Delete removes a per-connection metadata key.
func (c *Conn) Delete(key string) { c.meta.Delete(key) }

// SetReadLimit overrides the inbound message size cap for this connection.
func (c *Conn) SetReadLimit(n int64) { c.conn.SetReadLimit(n) }

// SetSerialize overrides the serializer used by Send.
func (c *Conn) SetSerialize(serialize def.Serialize) {
	if serialize == nil {
		c.serialize.Store(nil)
		return
	}
	c.serialize.Store(&serializeBox{s: serialize})
}

func (c *Conn) getSerialize() def.Serialize {
	if box := c.serialize.Load(); box != nil && box.s != nil {
		return box.s
	}
	if def.DefaultContext != nil && def.DefaultContext.Serialize != nil {
		return def.DefaultContext.Serialize
	}
	return nil
}

// SetOnError sets a single error callback (backwards-compatible with WSCtx).
// Concurrency-safe; prefer OnError when registering multiple listeners.
func (c *Conn) SetOnError(f func(err error)) {
	c.hookMu.Lock()
	c.legacyOnError = f
	c.hookMu.Unlock()
}

// OnError appends an error callback invoked on unexpected read/write/handler errors.
func (c *Conn) OnError(f func(err error)) {
	if f == nil {
		return
	}
	c.hookMu.Lock()
	c.onErrors = append(c.onErrors, f)
	c.hookMu.Unlock()
}

// OnClose registers a callback invoked once when the connection closes.
// If the connection is already closed, f is invoked immediately.
func (c *Conn) OnClose(f func()) {
	if f == nil {
		return
	}
	c.hookMu.Lock()
	if c.closed.Load() {
		c.hookMu.Unlock()
		c.runHookSafe(f)
		return
	}
	c.onCloses = append(c.onCloses, f)
	c.hookMu.Unlock()
}

func (c *Conn) emitError(err error) {
	if err == nil {
		return
	}
	c.hookMu.Lock()
	legacy := c.legacyOnError
	hooks := make([]func(error), len(c.onErrors))
	copy(hooks, c.onErrors)
	c.hookMu.Unlock()

	if legacy != nil {
		c.runHookSafe(func() { legacy(err) })
	}
	for _, h := range hooks {
		h := h
		c.runHookSafe(func() { h(err) })
	}
}

func (c *Conn) runHookSafe(fn func()) {
	defer func() {
		if r := recover(); r != nil {
			log.Errorf("websocket hook panic (id=%s): %v\n%s", c.id, r, debug.Stack())
		}
	}()
	fn()
}

// Ping sends a WebSocket Ping control frame with the configured write deadline.
func (c *Conn) Ping() error {
	if c.IsClosed() {
		return ErrClosed
	}
	deadline := time.Now().Add(c.cfg.effectiveWriteWait())
	if c.writeCh == nil {
		c.writeMu.Lock()
		defer c.writeMu.Unlock()
		if c.IsClosed() {
			return ErrClosed
		}
		return c.conn.WriteControl(websocket.PingMessage, nil, deadline)
	}
	return c.conn.WriteControl(websocket.PingMessage, nil, deadline)
}

// Read implements io.Reader over inbound WebSocket message frames.
func (c *Conn) Read(p []byte) (n int, err error) {
	if c.reader == nil {
		_, reader, err := c.conn.NextReader()
		if err != nil {
			return 0, err
		}
		c.reader = reader
	}
	n, err = c.reader.Read(p)
	if err != nil {
		if errors.Is(err, io.EOF) {
			c.reader = nil
		}
		return n, err
	}
	if c.cfg.PongWait > 0 {
		_ = c.conn.SetReadDeadline(time.Now().Add(c.cfg.PongWait))
	}
	return n, nil
}

// Write implements io.Writer by writing p as a single binary WebSocket message
// protected by the write lock and configured write deadline.
func (c *Conn) Write(p []byte) (n int, err error) {
	if c.IsClosed() {
		return 0, ErrClosed
	}
	if c.writeCh != nil {
		cp := make([]byte, len(p))
		copy(cp, p)
		if err := c.SendRaw(BinaryMessage, cp); err != nil {
			return 0, err
		}
		return len(p), nil
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.IsClosed() {
		return 0, ErrClosed
	}
	if err := c.conn.SetWriteDeadline(time.Now().Add(c.cfg.effectiveWriteWait())); err != nil {
		return 0, err
	}
	writer, err := c.conn.NextWriter(BinaryMessage)
	if err != nil {
		return 0, err
	}
	n, err = writer.Write(p)
	if closeErr := writer.Close(); closeErr != nil && err == nil {
		err = closeErr
	}
	return n, err
}

// ReadMessage reads the next complete WebSocket message and refreshes the read deadline.
func (c *Conn) ReadMessage() (Message, error) {
	mt, data, err := c.conn.ReadMessage()
	if err != nil {
		return Message{}, err
	}
	if c.cfg.PongWait > 0 {
		_ = c.conn.SetReadDeadline(time.Now().Add(c.cfg.PongWait))
	}
	return Message{Type: mt, Data: data}, nil
}

// ReadJSON reads the next message and JSON-unmarshals it into v.
func (c *Conn) ReadJSON(v any) error {
	msg, err := c.ReadMessage()
	if err != nil {
		return err
	}
	return msg.JSON(v)
}

// Receive blocks reading inbound messages and invokes f for each message.
// Panics inside f are recovered so a single faulty connection never crashes
// the server. The connection is automatically closed when Receive returns.
func (c *Conn) Receive(f func(messageType int, p []byte)) {
	c.ReceiveMessage(func(msg Message) error {
		if f != nil {
			f(msg.Type, msg.Data)
		}
		return nil
	})
}

// ReceiveMessage blocks reading inbound messages and invokes f for each Message.
// Returning a non-nil error from f reports the error to OnError hooks and closes
// the connection cleanly. Panics inside f are recovered and close the connection
// with CloseInternalServerErr.
func (c *Conn) ReceiveMessage(f func(msg Message) error) {
	defer func() { _ = c.Close() }()
	for {
		msg, err := c.ReadMessage()
		if err != nil {
			if !c.IsClosed() && websocket.IsUnexpectedCloseError(err,
				websocket.CloseGoingAway,
				websocket.CloseNormalClosure,
				websocket.CloseNoStatusReceived) {
				log.Errorf("websocket read error (id=%s): %v", c.id, err)
				c.emitError(err)
			}
			return
		}
		if f == nil {
			continue
		}
		panicked, err := c.invokeCallback(f, msg)
		if panicked {
			c.emitError(err)
			_ = c.CloseWith(CloseInternalServerErr, "internal server error")
			return
		}
		if err != nil {
			c.emitError(err)
			return
		}
	}
}

// Wait blocks until the connection closes while pumping incoming control frames
// (Ping/Pong/Close). Use Wait in push-only handlers so peer disconnects are
// detected immediately instead of lingering as zombie connections.
func (c *Conn) Wait() {
	c.ReceiveMessage(nil)
}

func (c *Conn) invokeCallback(f func(Message) error, msg Message) (panicked bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			err = fmt.Errorf("websocket callback panic: %v", r)
			log.Errorf("websocket callback panic (id=%s): %v\n%s", c.id, r, debug.Stack())
		}
	}()
	return false, f(msg)
}

// SendRaw writes a pre-encoded payload of messageType (TextMessage or BinaryMessage)
// with write deadline protection (or enqueues it if WriteQueueSize > 0).
func (c *Conn) SendRaw(messageType int, data []byte) error {
	if c.IsClosed() {
		return ErrClosed
	}
	if c.writeCh != nil {
		// Copy buffer so caller mutation after enqueue cannot race with writeLoop.
		cp := make([]byte, len(data))
		copy(cp, data)
		select {
		case <-c.done:
			return ErrClosed
		case c.writeCh <- writeItem{msgType: messageType, data: cp}:
			return nil
		default:
			return ErrWriteQueueFull
		}
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.IsClosed() {
		return ErrClosed
	}
	if err := c.conn.SetWriteDeadline(time.Now().Add(c.cfg.effectiveWriteWait())); err != nil {
		return err
	}
	return c.conn.WriteMessage(messageType, data)
}

// SendText sends a UTF-8 text message.
func (c *Conn) SendText(text string) error {
	return c.SendRaw(TextMessage, []byte(text))
}

// SendBinary sends a raw binary message.
func (c *Conn) SendBinary(data []byte) error {
	return c.SendRaw(BinaryMessage, data)
}

// SendJSON marshals v as JSON outside the write lock and sends it as a text frame.
func (c *Conn) SendJSON(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.SendRaw(TextMessage, b)
}

// WriteJSON sends v as a JSON text message. Equivalent to SendJSON.
func (c *Conn) WriteJSON(o any) error {
	return c.SendJSON(o)
}

// Send encodes o using the configured def.Serialize (default JSON, plain strings
// as raw text) and sends it. Unlike the raw serializer, encoding failures are
// returned as errors rather than panicking.
func (c *Conn) Send(o any) error {
	msgType, data, err := encodePayload(c.getSerialize(), o)
	if err != nil {
		return err
	}
	return c.SendRaw(msgType, data)
}

func encodePayload(ser def.Serialize, o any) (int, []byte, error) {
	switch v := o.(type) {
	case nil:
		return 0, nil, errors.New("websocket: cannot send nil payload")
	case []byte:
		return BinaryMessage, v, nil
	case string:
		return TextMessage, []byte(v), nil
	}
	if ser == nil {
		b, err := json.Marshal(o)
		if err != nil {
			return 0, nil, err
		}
		return TextMessage, b, nil
	}
	content, err := safeEncode(ser, o)
	if err != nil {
		return 0, nil, err
	}
	msgType := TextMessage
	if !strings.Contains(content.ContentType, "json") && !strings.Contains(content.ContentType, "text") {
		msgType = BinaryMessage
	}
	return msgType, content.Bytes, nil
}

func safeEncode(ser def.Serialize, o any) (content *def.Content, err error) {
	defer func() {
		if r := recover(); r != nil {
			if e, ok := r.(error); ok {
				err = e
			} else {
				err = fmt.Errorf("websocket encode panic: %v", r)
			}
		}
	}()
	content = ser.Encode(o)
	if content == nil {
		return nil, errors.New("websocket: encode returned nil content")
	}
	return content, nil
}

// SetWsLabel registers this connection under label in the default label hub.
// Calling SetWsLabel again replaces this connection's previous label cleanly.
// For rooms, multi-device keys, or isolated hubs, prefer ws.NewHub().
func (c *Conn) SetWsLabel(label string) error {
	if label == "" {
		return errors.New("websocket: empty label")
	}
	c.labelMu.Lock()
	defer c.labelMu.Unlock()
	if c.label == label {
		return nil
	}
	if err := labelHub.Register(label, c); err != nil {
		return fmt.Errorf("websocket: failed to register label %q: %w", label, err)
	}
	c.label = label
	return nil
}

// Label returns the label assigned via SetWsLabel, if any.
func (c *Conn) Label() string {
	c.labelMu.Lock()
	defer c.labelMu.Unlock()
	return c.label
}

// Close gracefully closes the connection with CloseNormalClosure.
// Safe to call concurrently and multiple times.
func (c *Conn) Close() error {
	return c.CloseWith(CloseNormalClosure, "")
}

// CloseWith gracefully closes the connection with a custom close code and reason.
// Safe to call concurrently and multiple times.
func (c *Conn) CloseWith(code int, reason string) error {
	return c.closeInternal(code, reason, false)
}

func (c *Conn) closeInternal(code int, reason string, fromPeer bool) error {
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		c.cancel()
		close(c.done)

		// Send a close control frame only if the peer did not initiate the close.
		if !fromPeer && !c.peerClosed.Load() && c.conn != nil {
			wait := c.cfg.effectiveWriteWait()
			if wait > 2*time.Second {
				wait = 2 * time.Second
			}
			msg := websocket.FormatCloseMessage(code, reason)
			if c.writeCh == nil {
				c.writeMu.Lock()
				c.closeErr = c.conn.WriteControl(websocket.CloseMessage, msg, time.Now().Add(wait))
				c.writeMu.Unlock()
			} else {
				c.closeErr = c.conn.WriteControl(websocket.CloseMessage, msg, time.Now().Add(wait))
			}
		}

		if c.conn != nil {
			_ = c.conn.Close()
		}

		globalRegistry.remove(c)

		c.hookMu.Lock()
		hooks := c.onCloses
		c.onCloses = nil
		c.hookMu.Unlock()

		for _, fn := range hooks {
			c.runHookSafe(fn)
		}
	})
	return c.closeErr
}
