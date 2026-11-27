package http

import (
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/textproto"
	"reflect"

	"go.aew.app/api.v1/def"
	"go.aew.app/api.v1/intercept"
	"go.aew.app/api.v1/log"
)

const (
	ctxKeyCallDataNil        = "CALLDATA_NIL"
	ctxKeyCallDataRetAdapter = "CALLDATA_RetAdapter"
	ctxKeyCallData           = "CALLDATA"
	ctxKeyMatch              = "MATCH"
	ctxKeyMatchMethod        = "MATCH_METHOD"
	ctxKeyMatchMethodAllow   = "MATCH_METHOD_ALLOW"
)

var (
	_ intercept.HttpIntercept = (*ApiInter)(nil)
	_ intercept.HttpIntercept = (*ApiResponse)(nil)
)

type ApiInter struct {
	match     def.Match
	caller    def.Caller
	serialize def.Serialize
}

type ApiResponse struct{}

// ApiRespose is a backwards-compatible alias for ApiResponse.
type ApiRespose = ApiResponse

func NewApiResponse() *ApiResponse {
	return &ApiResponse{}
}

// NewApiRespose is a backwards-compatible alias for NewApiResponse.
func NewApiRespose() *ApiResponse {
	return NewApiResponse()
}

// Http implements intercept.HttpIntercept.
func (resp *ApiResponse) Http(rw http.ResponseWriter, req *http.Request, ctx *intercept.HttpContext) bool {
	if _, load := ctx.LoadAndDelete(ctxKeyCallDataNil); load {
		WriteResponse(rw, req, nil)
		return true
	}
	// RetAdapter handling
	if v, load := ctx.LoadAndDelete(ctxKeyCallDataRetAdapter); load {
		if adapter, ok := v.(def.RetAdapter); ok {
			WriteRetResponse(rw, req, adapter)
			return true
		}
	}

	if v, load := ctx.LoadAndDelete(ctxKeyCallData); load {
		if content, ok := v.(*def.Content); ok {
			WriteResponse(rw, req, content)
			return true
		}
	}
	return false
}

// Order implements intercept.HttpIntercept.
func (*ApiResponse) Order() def.HandlerOrder {
	return math.MaxUint - 100
}

func NewApiIntercept(match def.Match, caller def.Caller, serialize def.Serialize, _ *def.MethodsPools) intercept.HttpIntercept {
	return &ApiInter{
		match:     match,
		caller:    caller,
		serialize: serialize,
	}
}

func (api *ApiInter) Http(rw http.ResponseWriter, req *http.Request, ctx *intercept.HttpContext) bool {
	log.Tracef("incoming req HttpMethod [%s] , Url [%s]", req.Method, req.URL.String())
	entry := api.match.Match(req.URL)
	req.Header.Del(def.HEAD_CONST)
	if entry == nil {
		log.Tracef("not match %s", req.URL)
		ctx.Store(ctxKeyMatch, 0)
		return false
	}
	if req.Method != entry.HttpMethod &&
		!(req.Method == http.MethodHead && entry.HttpMethod == http.MethodGet) {
		log.Warnf("not support HttpMethod %s", req.Method)
		ctx.Store(ctxKeyMatchMethod, req.Method)
		ctx.Store(ctxKeyMatchMethodAllow, entry.HttpMethod)
		return false
	}
	if entry.Fn != nil {
		iRet := api.caller.Call(entry, def.WithRequest(rw, req))
		// Empty sentinel indicates the handler already took ownership of the response (e.g. WebSocket).
		if iRet == def.Empty("") {
			return false
		}
		if iRet == nil {
			ctx.Store(ctxKeyCallDataNil, 1)
			return false
		}
		// RetAdapter handling
		if hasRetAdapter(reflect.TypeOf(iRet)) {
			ctx.Store(ctxKeyCallDataRetAdapter, iRet)
			return false
		}
		// Serialize the value
		h := api.serialize.Encode(iRet)
		if h != nil {
			ctx.Store(ctxKeyCallData, h)
			return false
		}
		return false
	}
	return false
}

func applyHeader(h http.Header, k, v string) {
	switch textproto.CanonicalMIMEHeaderKey(k) {
	case "Content-Type", "Content-Length", "Content-Encoding", "Content-Disposition", "Location":
		h.Set(k, v)
	default:
		h.Add(k, v)
	}
}

func WriteRetResponse(rw http.ResponseWriter, req *http.Request, adapter def.RetAdapter) {
	if adapter == nil {
		return
	}
	if closer, ok := adapter.(io.Closer); ok {
		defer func() {
			if err := closer.Close(); err != nil {
				log.Error(err)
			}
		}()
	}

	appendSysHeader(rw, req)
	header := rw.Header()
	// Set Content-Type
	if ct := adapter.ContentType(); ct != "" {
		header.Set(def.Content_Type, ct)
	}

	// If adapter implements def.AppendHeader, apply custom headers.
	if v, b := adapter.(def.AppendHeader); b {
		mHeader := v.Append(&readHead{
			req: req,
		})
		for k, v1 := range mHeader {
			applyHeader(header, k, v1)
		}
	}

	// Set HTTP status code if valid.
	if v, b := adapter.(def.HttpStatus); b {
		if code := v.Code(); code > 0 {
			rw.WriteHeader(code)
		}
	}

	// HEAD requests must not write a response body.
	if req != nil && req.Method == http.MethodHead {
		return
	}

	// Stream body if non-nil.
	if r := adapter.Return(); r != nil {
		if _, err := io.Copy(rw, r); err != nil {
			log.Error(err)
		}
	}
}

func appendSysHeader(rw http.ResponseWriter, req *http.Request) {
	if req == nil {
		return
	}
	apHeader := req.Header.Get(def.HEAD_CONST)
	if apHeader == "" {
		return
	}
	m := make(map[string]string)
	if err := json.Unmarshal([]byte(apHeader), &m); err == nil {
		header := rw.Header()
		for k, v := range m {
			applyHeader(header, k, v)
		}
	}
}

func WriteResponse(rw http.ResponseWriter, req *http.Request, content *def.Content) {
	appendSysHeader(rw, req)
	if content == nil {
		rw.WriteHeader(http.StatusOK)
		return
	}
	header := rw.Header()
	header.Set(def.Content_Type, content.ContentType)
	rw.WriteHeader(http.StatusOK)
	if req != nil && req.Method == http.MethodHead {
		return
	}
	if _, err := rw.Write(content.Bytes); err != nil {
		log.Error(err)
	}
}

func (api *ApiInter) Order() def.HandlerOrder {
	return def.Handler_API
}
