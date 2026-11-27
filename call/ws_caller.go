package call

import (
	"runtime/debug"

	"go.aew.app/api.v1/def"
	"go.aew.app/api.v1/log"
)

var _ def.Caller = (*WsCaller)(nil)

type WsCaller struct {
	TraceCaller
}

func NewWsCaller(serialize def.Serialize, pool *def.MethodsPools) *WsCaller {
	return &WsCaller{
		TraceCaller: *NewTraceCaller(serialize, pool),
	}
}

// Call implements def.Caller.
//
// It relies on req.IsHijacked() rather than inspecting request headers, so
// middleware rejections (e.g. 401/403) and pre-upgrade HTTP errors (e.g. 426)
// are preserved verbatim. If a handler panics after upgrading a connection, the
// panic is recovered here and the connection is closed immediately instead of
// attempting to write an HTTP 500 body onto a hijacked socket.
func (w *WsCaller) Call(f *def.Entry, req *def.Request) (ret interface{}) {
	defer func() {
		if r := recover(); r != nil {
			if req != nil && req.IsHijacked() {
				method, urlStr := "", ""
				if req.Request != nil {
					method = req.Method
					if req.URL != nil {
						urlStr = req.URL.String()
					}
				}
				log.Errorf("websocket handler panic recovered on %s %s: %v\n%s",
					method, urlStr, r, debug.Stack())
				req.RunOnPanic()
				ret = def.Empty("")
				return
			}
			panic(r)
		}
	}()

	x := w.TraceCaller.Call(f, req)
	if req != nil && req.IsHijacked() {
		return def.Empty("")
	}
	return x
}
