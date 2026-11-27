package types

import (
	"fmt"
	"net/http"
	"reflect"

	"github.com/gorilla/websocket"
	"go.aew.app/api.v1/call/rettypes"
	"go.aew.app/api.v1/def"
	"go.aew.app/api.v1/kit/ws"
	"go.aew.app/api.v1/log"
)

var (
	_ def.Adapter         = (*WSType)(nil)
	_ def.DeferredAdapter = (*WSType)(nil)

	wsConnPtrType     = reflect.TypeOf((*ws.Conn)(nil))
	wsConnValType     = wsConnPtrType.Elem()
	wsUpgraderPtrType = reflect.TypeOf((*ws.Upgrader)(nil))
)

type WSType struct{}

// Deferred ensures all regular request parameters (query/path/required) are
// bound and validated before performing the WebSocket protocol upgrade.
func (*WSType) Deferred() bool { return true }

func upgradeRequiredResp() *rettypes.Resp {
	return rettypes.NewResp(map[string]string{
		"error": "websocket upgrade required",
	}).SetCode(http.StatusUpgradeRequired).SetHeader(map[string]string{
		"Upgrade": "websocket",
	})
}

func resolveWSConfig(param *def.ParamWarp) ws.Config {
	if param.MethodInfo != nil {
		if v, ok := param.MethodInfo.KV.Load(ws.ConfigKVKey); ok {
			switch cfg := v.(type) {
			case ws.Config:
				return cfg
			case []ws.Option:
				return ws.BuildConfig(cfg...)
			}
		}
	}
	return ws.DefaultConfig()
}

func (*WSType) Mapper(param *def.ParamWarp) reflect.Value {
	if param.PTyp == wsConnValType {
		panic(fmt.Errorf("websocket: handler parameter %q must be pointer *ws.Conn, not value ws.Conn", param.PName))
	}

	cfg := resolveWSConfig(param)
	onUpgraded := func(conn *ws.Conn) {
		param.Request.MarkHijacked()
		if conn != nil {
			param.Request.OnPanic(func() {
				_ = conn.CloseWith(ws.CloseInternalServerErr, "internal server error")
			})
		}
	}

	up := ws.NewUpgrader(param.Request.ResponseWriter(), param.Request.Request, cfg, onUpgraded)

	if param.PTyp == wsUpgraderPtrType {
		return reflect.ValueOf(up)
	}

	if param.PTyp != wsConnPtrType {
		panic(fmt.Errorf("websocket: unsupported parameter type %v", param.PTyp))
	}

	if !websocket.IsWebSocketUpgrade(param.Request.Request) {
		panic(def.CallAbort{Response: upgradeRequiredResp()})
	}

	conn, err := up.Upgrade(nil)
	if err != nil {
		log.Errorf("websocket upgrade failed for %s: %v", param.Request.URL, err)
		// up.Upgrade already wrote the HTTP error response (e.g. 400/403/503) and marked hijacked.
		panic(def.CallAbort{Response: def.Empty("")})
	}
	return reflect.ValueOf(conn)
}

func (*WSType) Register() []reflect.Type {
	return []reflect.Type{
		wsConnValType,
		wsConnPtrType,
		wsUpgraderPtrType,
	}
}
