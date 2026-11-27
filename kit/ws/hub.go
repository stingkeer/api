package ws

import (
	"context"
	"sync"
	"sync/atomic"

	"go.aew.app/api.v1/def"
	"go.aew.app/api.v1/log"
)

// ---------------------------------------------------------------------------
// Global active connection registry (tracks every live *Conn)
// ---------------------------------------------------------------------------

type connRegistry struct {
	mu    sync.RWMutex
	conns map[*Conn]struct{}
	max   atomic.Int32
}

var globalRegistry = func() *connRegistry {
	r := &connRegistry{conns: make(map[*Conn]struct{})}
	r.max.Store(10000)
	return r
}()

func (r *connRegistry) canAccept() bool {
	limit := r.max.Load()
	if limit <= 0 {
		return true
	}
	r.mu.RLock()
	n := len(r.conns)
	r.mu.RUnlock()
	if int32(n) >= limit {
		log.Warnf("websocket max connections %d reached", limit)
		return false
	}
	return true
}

func (r *connRegistry) add(c *Conn) {
	r.mu.Lock()
	r.conns[c] = struct{}{}
	r.mu.Unlock()
}

func (r *connRegistry) remove(c *Conn) {
	r.mu.Lock()
	delete(r.conns, c)
	r.mu.Unlock()
}

func (r *connRegistry) snapshot() []*Conn {
	r.mu.RLock()
	list := make([]*Conn, 0, len(r.conns))
	for c := range r.conns {
		list = append(list, c)
	}
	r.mu.RUnlock()
	return list
}

// SetMaxConnections sets the maximum number of concurrent active WebSocket
// connections across the process. Values <= 0 disable the limit.
func SetMaxConnections(n int32) {
	globalRegistry.max.Store(n)
}

// ActiveCount returns the total number of currently open WebSocket connections.
func ActiveCount() int {
	globalRegistry.mu.RLock()
	defer globalRegistry.mu.RUnlock()
	return len(globalRegistry.conns)
}

// CloseAll closes every active WebSocket connection across the process.
func CloseAll() {
	for _, c := range globalRegistry.snapshot() {
		_ = c.Close()
	}
}

// Shutdown gracefully closes every active WebSocket connection with
// CloseGoingAway and waits for them to finish or for ctx to expire.
func Shutdown(ctx context.Context) error {
	conns := globalRegistry.snapshot()
	var wg sync.WaitGroup
	for _, c := range conns {
		wg.Add(1)
		go func(conn *Conn) {
			defer wg.Done()
			_ = conn.CloseWith(CloseGoingAway, "server shutting down")
		}(c)
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ---------------------------------------------------------------------------
// Hub: instantiable connection, multi-device key, room & broadcast manager
// ---------------------------------------------------------------------------

// ReplacePolicy controls what happens when Hub.Register exceeds maxConnsPerKey.
type ReplacePolicy int

const (
	// ReplaceNone allows unlimited connections per key when maxConnsPerKey <= 0.
	ReplaceNone ReplacePolicy = iota
	// ReplaceReject rejects the new registration with ErrKeyLimitReached.
	ReplaceReject
	// ReplaceOldest closes and evicts the oldest connection under the same key.
	ReplaceOldest
)

// HubOption customizes a Hub.
type HubOption func(*Hub)

// WithHubMaxConns caps total unique connections managed by this Hub.
func WithHubMaxConns(n int) HubOption {
	return func(h *Hub) { h.maxConns = n }
}

// WithMaxConnsPerKey caps connections registered under a single key and defines
// the policy (ReplaceReject or ReplaceOldest) when the cap is reached.
func WithMaxConnsPerKey(n int, policy ReplacePolicy) HubOption {
	return func(h *Hub) {
		h.maxPerKey = n
		h.replacePolicy = policy
	}
}

// WithHubSerialize sets the serializer used by Hub SendTo/Broadcast methods.
func WithHubSerialize(s def.Serialize) HubOption {
	return func(h *Hub) { h.serialize = s }
}

type connEntry struct {
	key   string
	rooms map[string]struct{}
}

// Hub manages WebSocket connections by logical keys (e.g. user IDs) and rooms
// (topics/channels), providing single-encode broadcasting and automatic cleanup
// on connection close.
type Hub struct {
	mu            sync.RWMutex
	maxConns      int
	maxPerKey     int
	replacePolicy ReplacePolicy
	serialize     def.Serialize

	conns map[*Conn]*connEntry
	keys  map[string][]*Conn // ordered oldest -> newest
	rooms map[string]map[*Conn]struct{}
}

// NewHub creates an isolated Hub instance.
func NewHub(opts ...HubOption) *Hub {
	h := &Hub{
		conns: make(map[*Conn]*connEntry),
		keys:  make(map[string][]*Conn),
		rooms: make(map[string]map[*Conn]struct{}),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}
	return h
}

func (h *Hub) getSerialize() def.Serialize {
	if h.serialize != nil {
		return h.serialize
	}
	if def.DefaultContext != nil {
		return def.DefaultContext.Serialize
	}
	return nil
}

// Register associates c with key (such as a user ID). A single key may hold
// multiple connections (multi-device) unless restricted via WithMaxConnsPerKey.
// The connection is automatically unregistered when it closes.
func (h *Hub) Register(key string, c *Conn) error {
	if c == nil || c.IsClosed() {
		return ErrClosed
	}

	var evicted []*Conn
	var needHook bool

	h.mu.Lock()
	entry, tracked := h.conns[c]
	if !tracked {
		if h.maxConns > 0 && len(h.conns) >= h.maxConns {
			h.mu.Unlock()
			return ErrMaxConnections
		}
	}

	if !tracked || entry.key != key {
		existing := h.keys[key]
		if h.maxPerKey > 0 && len(existing) >= h.maxPerKey {
			switch h.replacePolicy {
			case ReplaceOldest:
				overflow := len(existing) - h.maxPerKey + 1
				for i := 0; i < overflow; i++ {
					old := existing[i]
					evicted = append(evicted, old)
					if oe, ok := h.conns[old]; ok {
						oe.key = ""
					}
				}
				h.keys[key] = append([]*Conn(nil), existing[overflow:]...)
			default:
				h.mu.Unlock()
				return ErrKeyLimitReached
			}
		}

		// Detach from any previous key only after the new key check succeeds.
		if tracked && entry.key != "" && entry.key != key {
			h.removeFromKeyLocked(entry.key, c)
		}

		if !tracked {
			entry = &connEntry{rooms: make(map[string]struct{})}
			h.conns[c] = entry
			needHook = true
		}
		entry.key = key
		h.keys[key] = append(h.keys[key], c)
	}
	h.mu.Unlock()

	if needHook {
		c.OnClose(func() { h.Unregister(c) })
	}
	for _, old := range evicted {
		_ = old.CloseWith(ClosePolicyViolation, "replaced by new connection")
	}
	return nil
}

// Unregister removes c from its key and all joined rooms.
func (h *Hub) Unregister(c *Conn) {
	if c == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()

	entry, ok := h.conns[c]
	if !ok {
		return
	}
	if entry.key != "" {
		h.removeFromKeyLocked(entry.key, c)
	}
	for room := range entry.rooms {
		if members, exists := h.rooms[room]; exists {
			delete(members, c)
			if len(members) == 0 {
				delete(h.rooms, room)
			}
		}
	}
	delete(h.conns, c)
}

func (h *Hub) unregisterKey(key string, c *Conn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if entry, ok := h.conns[c]; ok && entry.key == key {
		entry.key = ""
	}
	h.removeFromKeyLocked(key, c)
}

func (h *Hub) removeFromKeyLocked(key string, target *Conn) {
	list := h.keys[key]
	for i, conn := range list {
		if conn == target {
			list = append(list[:i], list[i+1:]...)
			break
		}
	}
	if len(list) == 0 {
		delete(h.keys, key)
	} else {
		h.keys[key] = list
	}
}

// Get returns a snapshot of all connections registered under key.
func (h *Hub) Get(key string) []*Conn {
	h.mu.RLock()
	defer h.mu.RUnlock()
	list := h.keys[key]
	if len(list) == 0 {
		return nil
	}
	out := make([]*Conn, len(list))
	copy(out, list)
	return out
}

// GetOne returns the most recently registered connection under key, or nil.
func (h *Hub) GetOne(key string) *Conn {
	h.mu.RLock()
	defer h.mu.RUnlock()
	list := h.keys[key]
	if len(list) == 0 {
		return nil
	}
	return list[len(list)-1]
}

// Has reports whether at least one connection is registered under key.
func (h *Hub) Has(key string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.keys[key]) > 0
}

// Join adds c to room. A connection can join multiple rooms without calling
// Register first and is automatically removed from all rooms on close.
func (h *Hub) Join(room string, c *Conn) error {
	if c == nil || c.IsClosed() {
		return ErrClosed
	}
	var needHook bool

	h.mu.Lock()
	entry, tracked := h.conns[c]
	if !tracked {
		if h.maxConns > 0 && len(h.conns) >= h.maxConns {
			h.mu.Unlock()
			return ErrMaxConnections
		}
		entry = &connEntry{rooms: make(map[string]struct{})}
		h.conns[c] = entry
		needHook = true
	}
	entry.rooms[room] = struct{}{}
	members, ok := h.rooms[room]
	if !ok {
		members = make(map[*Conn]struct{})
		h.rooms[room] = members
	}
	members[c] = struct{}{}
	h.mu.Unlock()

	if needHook {
		c.OnClose(func() { h.Unregister(c) })
	}
	return nil
}

// Leave removes c from room.
func (h *Hub) Leave(room string, c *Conn) {
	if c == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if entry, ok := h.conns[c]; ok {
		delete(entry.rooms, room)
	}
	if members, ok := h.rooms[room]; ok {
		delete(members, c)
		if len(members) == 0 {
			delete(h.rooms, room)
		}
	}
}

// Rooms returns the names of rooms c currently belongs to.
func (h *Hub) Rooms(c *Conn) []string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	entry, ok := h.conns[c]
	if !ok || len(entry.rooms) == 0 {
		return nil
	}
	out := make([]string, 0, len(entry.rooms))
	for r := range entry.rooms {
		out = append(out, r)
	}
	return out
}

// RoomConns returns a snapshot of all connections in room.
func (h *Hub) RoomConns(room string) []*Conn {
	h.mu.RLock()
	defer h.mu.RUnlock()
	members := h.rooms[room]
	if len(members) == 0 {
		return nil
	}
	out := make([]*Conn, 0, len(members))
	for c := range members {
		out = append(out, c)
	}
	return out
}

// RoomSize returns the number of connections currently in room.
func (h *Hub) RoomSize(room string) int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.rooms[room])
}

// Len returns the number of unique connections currently tracked by this Hub.
func (h *Hub) Len() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.conns)
}

// SendTo encodes v once and sends it to every connection registered under key.
// Returns the number of connections to which the send succeeded.
func (h *Hub) SendTo(key string, v any) int {
	msgType, data, err := encodePayload(h.getSerialize(), v)
	if err != nil {
		log.Errorf("websocket hub encode failed: %v", err)
		return 0
	}
	return h.SendToRaw(key, msgType, data)
}

// SendToRaw sends pre-encoded bytes to every connection registered under key.
func (h *Hub) SendToRaw(key string, msgType int, data []byte) int {
	targets := h.Get(key)
	sent := 0
	for _, c := range targets {
		if err := c.SendRaw(msgType, data); err == nil {
			sent++
		}
	}
	return sent
}

// Broadcast encodes v once and sends it to all connections in this Hub,
// optionally skipping connections listed in except.
func (h *Hub) Broadcast(v any, except ...*Conn) int {
	msgType, data, err := encodePayload(h.getSerialize(), v)
	if err != nil {
		log.Errorf("websocket hub broadcast encode failed: %v", err)
		return 0
	}
	return h.BroadcastRaw(msgType, data, except...)
}

// BroadcastRaw sends pre-encoded bytes to all connections in this Hub,
// optionally skipping connections listed in except.
func (h *Hub) BroadcastRaw(msgType int, data []byte, except ...*Conn) int {
	skip := makeSkipSet(except)
	h.mu.RLock()
	targets := make([]*Conn, 0, len(h.conns))
	for c := range h.conns {
		if _, ignored := skip[c]; !ignored {
			targets = append(targets, c)
		}
	}
	h.mu.RUnlock()

	sent := 0
	for _, c := range targets {
		if err := c.SendRaw(msgType, data); err == nil {
			sent++
		}
	}
	return sent
}

// BroadcastRoom encodes v once and sends it to all connections in room,
// optionally skipping connections listed in except.
func (h *Hub) BroadcastRoom(room string, v any, except ...*Conn) int {
	msgType, data, err := encodePayload(h.getSerialize(), v)
	if err != nil {
		log.Errorf("websocket hub room broadcast encode failed: %v", err)
		return 0
	}
	return h.BroadcastRoomRaw(room, msgType, data, except...)
}

// BroadcastRoomRaw sends pre-encoded bytes to all connections in room,
// optionally skipping connections listed in except.
func (h *Hub) BroadcastRoomRaw(room string, msgType int, data []byte, except ...*Conn) int {
	skip := makeSkipSet(except)
	h.mu.RLock()
	members := h.rooms[room]
	targets := make([]*Conn, 0, len(members))
	for c := range members {
		if _, ignored := skip[c]; !ignored {
			targets = append(targets, c)
		}
	}
	h.mu.RUnlock()

	sent := 0
	for _, c := range targets {
		if err := c.SendRaw(msgType, data); err == nil {
			sent++
		}
	}
	return sent
}

func makeSkipSet(except []*Conn) map[*Conn]struct{} {
	if len(except) == 0 {
		return nil
	}
	skip := make(map[*Conn]struct{}, len(except))
	for _, c := range except {
		if c != nil {
			skip[c] = struct{}{}
		}
	}
	return skip
}

// CloseAll closes every connection managed by this Hub.
func (h *Hub) CloseAll() {
	h.mu.RLock()
	targets := make([]*Conn, 0, len(h.conns))
	for c := range h.conns {
		targets = append(targets, c)
	}
	h.mu.RUnlock()

	for _, c := range targets {
		_ = c.Close()
	}
}

// Shutdown gracefully closes every connection in this Hub with CloseGoingAway.
func (h *Hub) Shutdown(ctx context.Context) error {
	h.mu.RLock()
	targets := make([]*Conn, 0, len(h.conns))
	for c := range h.conns {
		targets = append(targets, c)
	}
	h.mu.RUnlock()

	var wg sync.WaitGroup
	for _, c := range targets {
		wg.Add(1)
		go func(conn *Conn) {
			defer wg.Done()
			_ = conn.CloseWith(CloseGoingAway, "hub shutting down")
		}(c)
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ---------------------------------------------------------------------------
// Backwards-compatible default label hub
// ---------------------------------------------------------------------------

// labelHub backs Conn.SetWsLabel and GetCtx with unique-label semantics.
var labelHub = NewHub(WithMaxConnsPerKey(1, ReplaceReject))

// DefaultHub returns the shared default label Hub.
func DefaultHub() *Hub { return labelHub }

// GetCtx retrieves a connection previously registered with Conn.SetWsLabel.
func GetCtx(label string) *WSCtx {
	return labelHub.GetOne(label)
}
