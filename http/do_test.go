package http

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"go.aew.app/api.v1/def"
	"go.aew.app/api.v1/intercept"
)

type stubIntercept struct {
	order def.HandlerOrder
	fn    func(rw http.ResponseWriter, req *http.Request, ctx *intercept.HttpContext) bool
}

func (s *stubIntercept) Http(rw http.ResponseWriter, req *http.Request, ctx *intercept.HttpContext) bool {
	if s.fn != nil {
		return s.fn(rw, req, ctx)
	}
	return false
}

func (s *stubIntercept) Order() def.HandlerOrder {
	return s.order
}

func resetHandles(t *testing.T) {
	t.Helper()
	prev := handlesPtr.Load()
	handlesPtr.Store(&handleChain{})
	t.Cleanup(func() {
		handlesPtr.Store(prev)
	})
}

func TestHandlesStableSort(t *testing.T) {
	var trace []string
	h := Handles{
		&stubIntercept{order: 20, fn: func(http.ResponseWriter, *http.Request, *intercept.HttpContext) bool { trace = append(trace, "20a"); return false }},
		&stubIntercept{order: 10, fn: func(http.ResponseWriter, *http.Request, *intercept.HttpContext) bool { trace = append(trace, "10a"); return false }},
		&stubIntercept{order: 20, fn: func(http.ResponseWriter, *http.Request, *intercept.HttpContext) bool { trace = append(trace, "20b"); return false }},
		&stubIntercept{order: 10, fn: func(http.ResponseWriter, *http.Request, *intercept.HttpContext) bool { trace = append(trace, "10b"); return false }},
	}
	h.Sort()

	ctx := intercept.NewHttpContext()
	for _, item := range h {
		item.Http(nil, nil, ctx)
	}

	got := strings.Join(trace, ",")
	want := "10a,10b,20a,20b"
	if got != want {
		t.Fatalf("stable sort order: want %q, got %q", want, got)
	}
}

func TestAddHttpHandleOrderValidation(t *testing.T) {
	resetHandles(t)

	// Nil handler is ignored without panicking.
	AddHttpHandle(nil)

	// Allowed user orders: 0, 1-99, >=1000.
	for _, ord := range []def.HandlerOrder{0, 1, 99, 1000, 1500} {
		AddHttpHandle(&stubIntercept{order: ord})
	}

	// Reserved system range: 100..999 must panic with clear message.
	for _, ord := range []def.HandlerOrder{100, 101, 500, 999} {
		func(o def.HandlerOrder) {
			defer func() {
				r := recover()
				if r == nil {
					t.Errorf("expected panic for reserved order %d", o)
				}
			}()
			AddHttpHandle(&stubIntercept{order: o})
		}(ord)
	}
}

func TestDoHttpShortCircuitAndPhases(t *testing.T) {
	t.Run("zero phase return true stops entire chain", func(t *testing.T) {
		resetHandles(t)
		var called []string
		addHttpHandle(&stubIntercept{order: 0, fn: func(rw http.ResponseWriter, _ *http.Request, _ *intercept.HttpContext) bool {
			called = append(called, "zero")
			rw.WriteHeader(http.StatusUnauthorized)
			return true
		}})
		addHttpHandle(&stubIntercept{order: 50, fn: func(http.ResponseWriter, *http.Request, *intercept.HttpContext) bool {
			called = append(called, "normal")
			return false
		}})
		addHttpHandle(&stubIntercept{order: 1000, fn: func(http.ResponseWriter, *http.Request, *intercept.HttpContext) bool {
			called = append(called, "resp")
			return false
		}})

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/test", nil)
		DoHttp(rec, req)

		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status: want 401, got %d", rec.Code)
		}
		if got := strings.Join(called, ","); got != "zero" {
			t.Fatalf("called phases: want %q, got %q", "zero", got)
		}
	})

	t.Run("normal phase return true stops response phase", func(t *testing.T) {
		resetHandles(t)
		var called []string
		addHttpHandle(&stubIntercept{order: 0, fn: func(http.ResponseWriter, *http.Request, *intercept.HttpContext) bool {
			called = append(called, "zero")
			return false
		}})
		addHttpHandle(&stubIntercept{order: 50, fn: func(rw http.ResponseWriter, _ *http.Request, _ *intercept.HttpContext) bool {
			called = append(called, "normal")
			rw.WriteHeader(http.StatusForbidden)
			return true
		}})
		addHttpHandle(&stubIntercept{order: 1000, fn: func(http.ResponseWriter, *http.Request, *intercept.HttpContext) bool {
			called = append(called, "resp")
			return false
		}})

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/test", nil)
		DoHttp(rec, req)

		if rec.Code != http.StatusForbidden {
			t.Fatalf("status: want 403, got %d", rec.Code)
		}
		if got := strings.Join(called, ","); got != "zero,normal" {
			t.Fatalf("called phases: want %q, got %q", "zero,normal", got)
		}
	})

	t.Run("SkipResponse skips gt1000 phase", func(t *testing.T) {
		resetHandles(t)
		var respCalled bool
		addHttpHandle(&stubIntercept{order: 50, fn: func(rw http.ResponseWriter, _ *http.Request, ctx *intercept.HttpContext) bool {
			ctx.SkipResponse()
			rw.WriteHeader(http.StatusAccepted)
			return false
		}})
		addHttpHandle(&stubIntercept{order: 1000, fn: func(http.ResponseWriter, *http.Request, *intercept.HttpContext) bool {
			respCalled = true
			return true
		}})

		rec := httptest.NewRecorder()
		DoHttp(rec, httptest.NewRequest(http.MethodGet, "/test", nil))

		if respCalled {
			t.Fatal("expected response phase to be skipped")
		}
		if rec.Code != http.StatusAccepted {
			t.Fatalf("status: want 202, got %d", rec.Code)
		}
	})
}

func TestDoHttpPanicRecoveryAndWriteErrorFallback(t *testing.T) {
	resetHandles(t)
	addHttpHandle(&stubIntercept{order: 10, fn: func(http.ResponseWriter, *http.Request, *intercept.HttpContext) bool {
		panic("boom")
	}})

	rec := httptest.NewRecorder()
	DoHttp(rec, httptest.NewRequest(http.MethodGet, "/panic", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status: want 500, got %d", rec.Code)
	}
	var e def.Error
	if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil {
		t.Fatalf("unmarshal error body: %v", err)
	}
	if e.ErrorMessage != "boom" {
		t.Fatalf("error message: want %q, got %q", "boom", e.ErrorMessage)
	}

	// WriteError must not panic again when err cannot be marshaled to JSON.
	rec2 := httptest.NewRecorder()
	WriteError(func() {}, rec2)
	if rec2.Code != http.StatusInternalServerError {
		t.Fatalf("fallback status: want 500, got %d", rec2.Code)
	}
	if rec2.Body.String() != string(fallbackErrorJSON) {
		t.Fatalf("fallback body: want %q, got %q", string(fallbackErrorJSON), rec2.Body.String())
	}
}

func TestDoHttpConcurrentAddAndExecute(t *testing.T) {
	resetHandles(t)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func(id int) {
			defer wg.Done()
			AddHttpHandle(&stubIntercept{order: def.HandlerOrder(1 + id)})
			AddHttpHandle(&stubIntercept{order: def.HandlerOrder(1000 + id)})
		}(i)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				rec := httptest.NewRecorder()
				DoHttp(rec, httptest.NewRequest(http.MethodGet, "/concurrent", nil))
			}
		}()
	}
	wg.Wait()
}
