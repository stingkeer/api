package http

import (
	"math"
	"net/http"

	"go.aew.app/api.v1/def"
	"go.aew.app/api.v1/intercept"
	"go.aew.app/api.v1/log"
)

var (
	_ intercept.HttpIntercept = (*NotFind)(nil)
)

type NotFind struct {
	serialize def.Serialize
}

func NewNotFind(serialize def.Serialize) *NotFind {
	return &NotFind{serialize: serialize}
}

// Http implements intercept.HttpIntercept.
func (n *NotFind) Http(rw http.ResponseWriter, req *http.Request, ctx *intercept.HttpContext) bool {
	// Path matched a route but the method did not: 405 (+Allow) instead of a
	// silently empty 200.
	if _, load := ctx.LoadAndDelete(ctxKeyMatchMethod); load {
		allow, _ := ctx.LoadAndDelete(ctxKeyMatchMethodAllow)
		allowStr, _ := allow.(string)
		n.methodNotAllowed(rw, req, allowStr)
		return true
	}
	if _, load := ctx.LoadAndDelete(ctxKeyMatch); load {
		n.notFindPath(rw, req, "Not find Path")
		return true
	}
	return true
}

// Order implements intercept.HttpIntercept.
func (*NotFind) Order() def.HandlerOrder {
	return math.MaxUint
}

func (n *NotFind) methodNotAllowed(rw http.ResponseWriter, req *http.Request, allow string) {
	header := rw.Header()
	if allow != "" {
		header.Set("Allow", allow)
	}
	var con *def.Content
	if n.serialize != nil {
		con = n.serialize.Encode(map[string]string{
			"path":   req.URL.String(),
			"msg":    http.StatusText(http.StatusMethodNotAllowed),
			"method": req.Method,
		})
	}
	if con != nil {
		header.Set(def.Content_Type, con.ContentType)
	}
	rw.WriteHeader(http.StatusMethodNotAllowed)
	if req.Method == http.MethodHead || con == nil {
		return
	}
	if _, err := rw.Write(con.Bytes); err != nil {
		log.Error(err)
	}
}

func (n *NotFind) notFindPath(rw http.ResponseWriter, req *http.Request, msg string) {
	if msg == "" {
		msg = "Not find Path"
	}
	var con *def.Content
	if n.serialize != nil {
		con = n.serialize.Encode(map[string]string{
			"path": req.URL.String(),
			"msg":  msg,
		})
	}
	header := rw.Header()
	if con != nil {
		header.Set(def.Content_Type, con.ContentType)
	}
	rw.WriteHeader(http.StatusNotFound)
	if req.Method == http.MethodHead || con == nil {
		return
	}
	if _, err := rw.Write(con.Bytes); err != nil {
		log.Error(err)
	}
}
