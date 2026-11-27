package api

import (
	"go.aew.app/api.v1/def"
	"go.aew.app/api.v1/kit/ws"
)

// WS registers a WebSocket endpoint on url with optional route-level WebSocket
// configuration (Origin checks, heartbeat intervals, read limits, write queue,
// subprotocols, etc.).
//
// Handlers may inject *ws.Conn for automatic upgrade after parameter validation:
//
//	api.WS(func(room string, c *ws.Conn) {
//		c.ReceiveMessage(func(msg ws.Message) error {
//			return c.SendText(room + ": " + msg.Text())
//		})
//	}, "/ws/<room>", ws.WithAllowedOrigins("https://example.com"))
//
// Or inject *ws.Upgrader for conditional upgrade (returning normal HTTP error
// responses before switching protocols):
//
//	api.WS(func(room string, up *ws.Upgrader) any {
//		if !roomExists(room) {
//			return api.NewResp("not found").SetCode(404)
//		}
//		c, err := up.Upgrade(nil)
//		if err != nil {
//			return nil
//		}
//		c.Wait()
//		return nil
//	}, "/ws/<room>")
func WS(f any, url string, opts ...ws.Option) def.Option {
	op := GET(f, url)
	op.StoreKV(ws.RouteKVKey, true)
	if len(opts) > 0 {
		copied := append([]ws.Option(nil), opts...)
		op.StoreKV(ws.ConfigKVKey, copied)
	}
	return op
}
