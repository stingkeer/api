package http

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"

	"go.aew.app/api.v1/def"
	"go.aew.app/api.v1/intercept"
	"go.aew.app/api.v1/log"
)

type Handles []intercept.HttpIntercept

type handleChain struct {
	zero   Handles
	normal Handles
	gt1000 Handles
}

var (
	handleMu   sync.Mutex
	handlesPtr atomic.Pointer[handleChain]

	pool = sync.Pool{
		New: func() any {
			return intercept.NewHttpContext()
		},
	}
)

func init() {
	handlesPtr.Store(&handleChain{})
}

func (h Handles) Sort() {
	slices.SortStableFunc(h, func(a, b intercept.HttpIntercept) int {
		return cmp.Compare(a.Order(), b.Order())
	})
}

func DoHttp(rw http.ResponseWriter, req *http.Request) {
	defer func() {
		if err := recover(); err != nil {
			method, urlStr := "", ""
			if req != nil {
				method = req.Method
				if req.URL != nil {
					urlStr = req.URL.String()
				}
			}
			log.Errorf("panic recovered on %s %s: %v\n%s", method, urlStr, err, debug.Stack())
			WriteError(handleError(err), rw)
		}
	}()

	mP := pool.Get().(*intercept.HttpContext)
	defer func() {
		mP.Clear()
		pool.Put(mP)
	}()

	chain := handlesPtr.Load()
	if chain == nil {
		return
	}

	// Execute order == 0 handlers. Returning true stops the entire chain.
	for _, handle := range chain.zero {
		if handle.Http(rw, req, mP) {
			return
		}
	}

	// Execute system and pre-response user handlers (order 1..999).
	// Returning true stops the entire chain.
	for _, handle := range chain.normal {
		if handle.Http(rw, req, mP) {
			return
		}
	}

	if mP.IsSkipResponse() {
		return
	}

	// Response phase: execute order >= 1000 handlers.
	for _, handle := range chain.gt1000 {
		if handle.Http(rw, req, mP) {
			return
		}
	}
}

func addHttpHandle(f intercept.HttpIntercept) {
	if f == nil {
		return
	}
	handleMu.Lock()
	defer handleMu.Unlock()

	cur := handlesPtr.Load()
	next := &handleChain{}
	if cur != nil {
		next.zero = cur.zero
		next.normal = cur.normal
		next.gt1000 = cur.gt1000
	}

	order := f.Order()
	switch {
	case order == 0:
		zero := make(Handles, len(next.zero)+1)
		copy(zero, next.zero)
		zero[len(next.zero)] = f
		next.zero = zero
	case order >= 1000:
		gt1000 := make(Handles, len(next.gt1000)+1)
		copy(gt1000, next.gt1000)
		gt1000[len(next.gt1000)] = f
		gt1000.Sort()
		next.gt1000 = gt1000
	default:
		normal := make(Handles, len(next.normal)+1)
		copy(normal, next.normal)
		normal[len(next.normal)] = f
		normal.Sort()
		next.normal = normal
	}

	handlesPtr.Store(next)
}

// AddHttpHandle registers a global HTTP interceptor.
// Orders 100-999 are reserved for the system; user handlers should use 0, 1-99, or >=1000.
func AddHttpHandle(f intercept.HttpIntercept) {
	if f == nil {
		return
	}
	order := f.Order()
	if order >= 100 && order < 1000 {
		panic(fmt.Errorf("HttpIntercept order %d is reserved for system (100-999); use 0, 1-99, or >=1000", order))
	}
	addHttpHandle(f)
}

var fallbackErrorJSON = []byte(`{"code":500,"error":"internal server error"}`)

func WriteError(err any, rw http.ResponseWriter) {
	bytes, e := json.Marshal(err)
	if e != nil {
		log.Errorf("WriteError marshal failed: %v", e)
		bytes = fallbackErrorJSON
	}
	rw.Header().Set(def.Content_Type, def.Content_JSON)
	rw.WriteHeader(http.StatusInternalServerError)
	if _, wErr := rw.Write(bytes); wErr != nil {
		log.Error(wErr)
	}
}
