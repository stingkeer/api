package def

import (
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
)

type requestState struct {
	hijacked atomic.Bool
	mu       sync.Mutex
	onPanic  []func()
}

type Request struct {
	*http.Request
	rw    http.ResponseWriter
	state *requestState
}

func (r *Request) ResponseWriter() http.ResponseWriter {
	return r.rw
}

// MarkHijacked records that the underlying HTTP response has been taken over
// (e.g. upgraded to WebSocket or already answered by an upgrader error).
func (r *Request) MarkHijacked() {
	if r != nil && r.state != nil {
		r.state.hijacked.Store(true)
	}
}

// IsHijacked reports whether MarkHijacked was called on this request.
func (r *Request) IsHijacked() bool {
	return r != nil && r.state != nil && r.state.hijacked.Load()
}

// OnPanic registers a cleanup callback executed if the route handler panics
// after the connection has been hijacked.
func (r *Request) OnPanic(fn func()) {
	if r == nil || r.state == nil || fn == nil {
		return
	}
	r.state.mu.Lock()
	r.state.onPanic = append(r.state.onPanic, fn)
	r.state.mu.Unlock()
}

// RunOnPanic runs and clears any panic cleanup callbacks registered on this request.
func (r *Request) RunOnPanic() {
	if r == nil || r.state == nil {
		return
	}
	r.state.mu.Lock()
	fns := r.state.onPanic
	r.state.onPanic = nil
	r.state.mu.Unlock()
	for _, fn := range fns {
		fn()
	}
}

func WithRequest(rw http.ResponseWriter, req *http.Request) *Request {
	return &Request{rw: rw, Request: req, state: &requestState{}}
}

type Serialize interface {
	ContentType() string
	Encode(interface{}) *Content
	// Decode interface{} is out
	Decode([]byte, interface{}) error
}

type Match interface {
	Match(url *url.URL) *Entry
	Add(key string, data interface{})
}

// Caller
type Caller interface {
	// Call request ==> object
	Call(f *Entry, req *Request) interface{}
}

type CallerTrace interface {
	Before() bool
	After()
}
