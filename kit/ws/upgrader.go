package ws

import (
	"net/http"

	"github.com/gorilla/websocket"
)

// Upgrader allows a handler to inspect request parameters and conditionally
// accept or reject a WebSocket handshake (for example returning HTTP 403/404)
// before switching protocols.
//
// Inject *ws.Upgrader into any route handler:
//
//	api.WS(func(room string, up *ws.Upgrader) any {
//	    if !roomExists(room) {
//	        return api.NewResp("room not found").SetCode(404)
//	    }
//	    conn, err := up.Upgrade(nil)
//	    if err != nil {
//	        return nil
//	    }
//	    conn.Wait()
//	    return nil
//	}, "/ws/<room>")
type Upgrader struct {
	rw         http.ResponseWriter
	req        *http.Request
	cfg        Config
	onUpgraded func(*Conn)
}

// NewUpgrader constructs an Upgrader bound to an HTTP request/response pair.
func NewUpgrader(rw http.ResponseWriter, req *http.Request, cfg Config, onUpgraded func(*Conn)) *Upgrader {
	return &Upgrader{
		rw:         rw,
		req:        req,
		cfg:        cfg,
		onUpgraded: onUpgraded,
	}
}

// Request returns the underlying *http.Request.
func (u *Upgrader) Request() *http.Request { return u.req }

// IsWebSocketUpgrade reports whether the request carries valid WebSocket upgrade headers.
func (u *Upgrader) IsWebSocketUpgrade() bool {
	return u.req != nil && websocket.IsWebSocketUpgrade(u.req)
}

// Upgrade performs the HTTP-to-WebSocket protocol switch and returns a managed *Conn.
// Extra opts override the route-level Config for this connection only.
func (u *Upgrader) Upgrade(responseHeader http.Header, opts ...Option) (*Conn, error) {
	if !u.IsWebSocketUpgrade() {
		return nil, ErrNotUpgrade
	}
	if !globalRegistry.canAccept() {
		http.Error(u.rw, ErrMaxConnections.Error(), http.StatusServiceUnavailable)
		if u.onUpgraded != nil {
			u.onUpgraded(nil)
		}
		return nil, ErrMaxConnections
	}

	cfg := u.cfg.Clone()
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	gUpgrader := websocket.Upgrader{
		ReadBufferSize:    cfg.ReadBufferSize,
		WriteBufferSize:   cfg.WriteBufferSize,
		Subprotocols:      cfg.Subprotocols,
		EnableCompression: cfg.EnableCompression,
		CheckOrigin:       cfg.CheckOrigin,
	}

	raw, err := gUpgrader.Upgrade(u.rw, u.req, responseHeader)
	if err != nil {
		// gorilla/websocket already wrote an HTTP error response (e.g. 400 or 403).
		if u.onUpgraded != nil {
			u.onUpgraded(nil)
		}
		return nil, err
	}

	c := newConnWithConfig(raw, u.req, cfg)
	if u.onUpgraded != nil {
		u.onUpgraded(c)
	}
	return c, nil
}
