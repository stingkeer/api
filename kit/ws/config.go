package ws

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"go.aew.app/api.v1/def"
)

const (
	// ConfigKVKey stores a route-scoped Config in def.MethodInfo.KV.
	ConfigKVKey = "_API_WS_CONFIG_"
	// RouteKVKey marks routes registered via api.WS in def.MethodInfo.KV.
	RouteKVKey = "_API_WS_ROUTE_"
)

var (
	// ErrClosed is returned when operating on a closed WebSocket connection.
	ErrClosed = errors.New("websocket: connection closed")
	// ErrWriteQueueFull is returned when a connection's async send queue is full.
	ErrWriteQueueFull = errors.New("websocket: write queue full")
	// ErrMaxConnections is returned when the active connection limit is reached.
	ErrMaxConnections = errors.New("websocket: max connections reached")
	// ErrNotUpgrade is returned when a request is not a WebSocket upgrade request.
	ErrNotUpgrade = errors.New("websocket: request is not a websocket upgrade")
	// ErrKeyLimitReached is returned when a Hub key cannot accept more connections.
	ErrKeyLimitReached = errors.New("websocket: key connection limit reached")

	// DefaultReadLimit caps inbound message size (DoS guard). Override per route
	// with WithReadLimit, per connection with SetReadLimit, or globally here.
	DefaultReadLimit int64 = 1 << 20 // 1MB

	// DefaultWriteWait is the default write deadline for control and data frames.
	DefaultWriteWait = 10 * time.Second

	// DefaultPongWait is the default time allowed to read the next pong or message.
	DefaultPongWait = 60 * time.Second

	// DefaultReadBufferSize is the default WebSocket read buffer size in bytes.
	DefaultReadBufferSize = 4096

	// DefaultWriteBufferSize is the default WebSocket write buffer size in bytes.
	DefaultWriteBufferSize = 4096

	// DefaultCheckOrigin validates the HTTP Origin header during handshake.
	// Defaults to CheckSameOrigin to protect against cross-site WebSocket hijacking.
	// Assign AllowAllOrigins or pass WithCheckOrigin / WithAllowedOrigins per route
	// if cross-origin browser connections are required.
	DefaultCheckOrigin = CheckSameOrigin

	defaultCfgMu   sync.RWMutex
	defaultCfgOpts []Option
)

// Config controls WebSocket handshake and connection lifecycle behavior.
type Config struct {
	ReadLimit         int64
	WriteWait         time.Duration
	PongWait          time.Duration
	PingPeriod        time.Duration // 0 = auto (90% of PongWait); < 0 = disable ping
	ReadBufferSize    int
	WriteBufferSize   int
	WriteQueueSize    int // 0 = synchronous write with mutex+deadline; > 0 = async bounded queue
	EnableCompression bool
	Subprotocols      []string
	CheckOrigin       func(r *http.Request) bool
	Serialize         def.Serialize
	OnError           func(c *Conn, err error)
	OnClose           func(c *Conn)
}

// Option customizes a Config.
type Option func(*Config)

// DefaultConfig returns a Config initialized with the package defaults
// and any options registered via SetDefaultConfig.
func DefaultConfig() Config {
	var ser def.Serialize
	if def.DefaultContext != nil {
		ser = def.DefaultContext.Serialize
	}
	cfg := Config{
		ReadLimit:       DefaultReadLimit,
		WriteWait:       DefaultWriteWait,
		PongWait:        DefaultPongWait,
		ReadBufferSize:  DefaultReadBufferSize,
		WriteBufferSize: DefaultWriteBufferSize,
		CheckOrigin:     DefaultCheckOrigin,
		Serialize:       ser,
	}
	defaultCfgMu.RLock()
	opts := append([]Option(nil), defaultCfgOpts...)
	defaultCfgMu.RUnlock()
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return cfg
}

// SetDefaultConfig appends package-wide default options applied to all new
// WebSocket routes and connections unless overridden per route.
func SetDefaultConfig(opts ...Option) {
	defaultCfgMu.Lock()
	defaultCfgOpts = append(defaultCfgOpts, opts...)
	defaultCfgMu.Unlock()
}

// BuildConfig builds a Config starting from DefaultConfig and applying opts.
func BuildConfig(opts ...Option) Config {
	cfg := DefaultConfig()
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return cfg
}

// Clone returns a shallow copy of Config with slices cloned.
func (c Config) Clone() Config {
	out := c
	if len(c.Subprotocols) > 0 {
		out.Subprotocols = append([]string(nil), c.Subprotocols...)
	}
	return out
}

func (c Config) effectiveWriteWait() time.Duration {
	if c.WriteWait > 0 {
		return c.WriteWait
	}
	return DefaultWriteWait
}

func (c Config) effectivePingPeriod() time.Duration {
	if c.PingPeriod < 0 {
		return 0
	}
	if c.PingPeriod > 0 {
		return c.PingPeriod
	}
	if c.PongWait > 0 {
		p := (c.PongWait * 9) / 10
		if p > 0 {
			return p
		}
	}
	return 0
}

// CheckSameOrigin allows requests without an Origin header (non-browser clients)
// and browser requests whose Origin host matches the request Host.
func CheckSameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

// AllowAllOrigins permits WebSocket handshakes from any Origin.
func AllowAllOrigins(_ *http.Request) bool { return true }

// AllowOrigins returns a CheckOrigin function permitting requests without an
// Origin header or whose Origin matches one of the allowed origins (e.g.
// "https://app.example.com" or "*").
func AllowOrigins(origins ...string) func(*http.Request) bool {
	normalized := make([]string, 0, len(origins))
	allowAll := false
	for _, o := range origins {
		o = strings.TrimSpace(strings.TrimRight(o, "/"))
		if o == "*" {
			allowAll = true
		}
		if o != "" {
			normalized = append(normalized, o)
		}
	}
	return func(r *http.Request) bool {
		if allowAll {
			return true
		}
		origin := strings.TrimSpace(strings.TrimRight(r.Header.Get("Origin"), "/"))
		if origin == "" {
			return true
		}
		for _, allowed := range normalized {
			if strings.EqualFold(origin, allowed) {
				return true
			}
		}
		return false
	}
}

// WithReadLimit sets the maximum inbound message size in bytes.
func WithReadLimit(n int64) Option {
	return func(c *Config) { c.ReadLimit = n }
}

// WithWriteWait sets the write deadline for data and control frames.
func WithWriteWait(d time.Duration) Option {
	return func(c *Config) { c.WriteWait = d }
}

// WithPongWait sets the read deadline extended on each pong or inbound message.
// Set <= 0 to disable read deadlines.
func WithPongWait(d time.Duration) Option {
	return func(c *Config) { c.PongWait = d }
}

// WithPingPeriod sets the interval between server-initiated ping frames.
// Set < 0 to disable automatic pings; 0 derives 90% of PongWait.
func WithPingPeriod(d time.Duration) Option {
	return func(c *Config) { c.PingPeriod = d }
}

// WithBufferSizes sets the read and write buffer sizes for the Upgrader.
func WithBufferSizes(read, write int) Option {
	return func(c *Config) {
		if read > 0 {
			c.ReadBufferSize = read
		}
		if write > 0 {
			c.WriteBufferSize = write
		}
	}
}

// WithWriteQueue enables an asynchronous bounded outbound queue of the given
// capacity per connection so slow consumers never block senders or broadcasts.
func WithWriteQueue(size int) Option {
	return func(c *Config) { c.WriteQueueSize = size }
}

// WithCompression enables RFC 7692 per-message compression negotiation.
func WithCompression(enable bool) Option {
	return func(c *Config) { c.EnableCompression = enable }
}

// WithSubprotocols sets the server's supported WebSocket subprotocols in
// preference order.
func WithSubprotocols(protos ...string) Option {
	return func(c *Config) { c.Subprotocols = append([]string(nil), protos...) }
}

// WithCheckOrigin overrides the Origin check function for the handshake.
func WithCheckOrigin(fn func(*http.Request) bool) Option {
	return func(c *Config) { c.CheckOrigin = fn }
}

// WithAllowedOrigins configures Origin validation using an explicit allow-list.
func WithAllowedOrigins(origins ...string) Option {
	return WithCheckOrigin(AllowOrigins(origins...))
}

// WithSerialize overrides the serializer used by Conn.Send.
func WithSerialize(s def.Serialize) Option {
	return func(c *Config) { c.Serialize = s }
}

// WithOnError registers a default error callback for connections on this route.
func WithOnError(fn func(c *Conn, err error)) Option {
	return func(c *Config) { c.OnError = fn }
}

// WithOnClose registers a default close callback for connections on this route.
func WithOnClose(fn func(c *Conn)) Option {
	return func(c *Config) { c.OnClose = fn }
}
