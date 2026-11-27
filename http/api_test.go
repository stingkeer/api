package http

import (
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"go.aew.app/api.v1/def"
	"go.aew.app/api.v1/intercept"
)

type testRetAdapter struct {
	ct          string
	code        int
	headers     map[string]string
	reader      io.Reader
	panicAppend bool
	closed      atomic.Bool
	readCalled  atomic.Bool
}

func (a *testRetAdapter) ContentType() string { return a.ct }
func (a *testRetAdapter) Return() io.Reader {
	a.readCalled.Store(true)
	return a.reader
}
func (a *testRetAdapter) Register() []reflect.Type {
	return []reflect.Type{reflect.TypeOf((*testRetAdapter)(nil))}
}
func (a *testRetAdapter) Append(def.ReadHeader) map[string]string {
	if a.panicAppend {
		panic("append failed")
	}
	return a.headers
}
func (a *testRetAdapter) Code() int { return a.code }
func (a *testRetAdapter) Close() error {
	a.closed.Store(true)
	return nil
}

type stubSerialize struct {
	ret *def.Content
}

func (s *stubSerialize) ContentType() string           { return def.Content_JSON }
func (s *stubSerialize) Decode([]byte, any) error      { return nil }
func (s *stubSerialize) Encode(any) *def.Content       { return s.ret }

func TestWriteRetResponseCloserOnPanicAndEdgeCases(t *testing.T) {
	t.Run("closes resource even when Append panics", func(t *testing.T) {
		a := &testRetAdapter{
			ct:          "text/plain",
			panicAppend: true,
			reader:      strings.NewReader("payload"),
		}
		func() {
			defer func() { _ = recover() }()
			WriteRetResponse(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil), a)
		}()
		if !a.closed.Load() {
			t.Fatal("expected adapter.Close() to run on panic via defer")
		}
	})

	t.Run("does not duplicate Content-Type and ignores Code == 0", func(t *testing.T) {
		a := &testRetAdapter{
			ct:      "text/plain",
			code:    0,
			headers: map[string]string{"Content-Type": "application/custom", "X-Custom": "1"},
			reader:  strings.NewReader("ok"),
		}
		rec := httptest.NewRecorder()
		WriteRetResponse(rec, httptest.NewRequest(http.MethodGet, "/", nil), a)

		cts := rec.Header().Values("Content-Type")
		if len(cts) != 1 || cts[0] != "application/custom" {
			t.Fatalf("Content-Type values: want [application/custom], got %v", cts)
		}
		if rec.Code != http.StatusOK || rec.Body.String() != "ok" {
			t.Fatalf("response: code=%d body=%q", rec.Code, rec.Body.String())
		}
		if !a.closed.Load() {
			t.Fatal("expected adapter to be closed")
		}
	})

	t.Run("HEAD skips body copy and Return()", func(t *testing.T) {
		a := &testRetAdapter{
			ct:     "text/plain",
			code:   http.StatusOK,
			reader: strings.NewReader("large-body"),
		}
		rec := httptest.NewRecorder()
		WriteRetResponse(rec, httptest.NewRequest(http.MethodHead, "/", nil), a)

		if a.readCalled.Load() {
			t.Fatal("expected HEAD request not to invoke Return() or read body")
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("expected empty body for HEAD, got %q", rec.Body.String())
		}
		if !a.closed.Load() {
			t.Fatal("expected adapter to be closed on HEAD")
		}
	})

	t.Run("nil reader and nil adapter do not panic", func(t *testing.T) {
		WriteRetResponse(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil), nil)
		a := &testRetAdapter{ct: "text/plain", code: http.StatusNoContent, reader: nil}
		rec := httptest.NewRecorder()
		WriteRetResponse(rec, httptest.NewRequest(http.MethodGet, "/", nil), a)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("status: want 204, got %d", rec.Code)
		}
	})
}

func TestWriteResponseHeadAndNil(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteResponse(rec, httptest.NewRequest(http.MethodGet, "/", nil), nil)
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Fatalf("nil content: code=%d body=%q", rec.Code, rec.Body.String())
	}

	recHead := httptest.NewRecorder()
	WriteResponse(recHead, httptest.NewRequest(http.MethodHead, "/", nil), &def.Content{
		ContentType: def.Content_JSON,
		Bytes:       []byte(`{"ok":true}`),
	})
	if recHead.Code != http.StatusOK || recHead.Body.Len() != 0 {
		t.Fatalf("HEAD response: code=%d body=%q", recHead.Code, recHead.Body.String())
	}
	if recHead.Header().Get(def.Content_Type) != def.Content_JSON {
		t.Fatalf("HEAD Content-Type: got %q", recHead.Header().Get(def.Content_Type))
	}
}

func TestNotFindHandles404And405AndNilSerialize(t *testing.T) {
	nf := NewNotFind(&stubSerialize{ret: &def.Content{
		ContentType: def.Content_JSON,
		Bytes:       []byte(`{"msg":"Not find Path"}`),
	}})

	// 405 Method Not Allowed
	ctx405 := intercept.NewHttpContext()
	ctx405.Store(ctxKeyMatchMethod, http.MethodPost)
	ctx405.Store(ctxKeyMatchMethodAllow, http.MethodGet)
	rec405 := httptest.NewRecorder()
	nf.Http(rec405, httptest.NewRequest(http.MethodPost, "/items", nil), ctx405)
	if rec405.Code != http.StatusMethodNotAllowed || rec405.Header().Get("Allow") != http.MethodGet {
		t.Fatalf("405: code=%d Allow=%q", rec405.Code, rec405.Header().Get("Allow"))
	}

	// 404 Not Found with HEAD suppresses body
	ctx404 := intercept.NewHttpContext()
	ctx404.Store(ctxKeyMatch, 0)
	rec404 := httptest.NewRecorder()
	nf.Http(rec404, httptest.NewRequest(http.MethodHead, "/missing", nil), ctx404)
	if rec404.Code != http.StatusNotFound || rec404.Body.Len() != 0 {
		t.Fatalf("404 HEAD: code=%d body=%q", rec404.Code, rec404.Body.String())
	}

	// Nil serializer or nil Encode output must not panic
	nfNil := NewNotFind(&stubSerialize{ret: nil})
	ctxNil := intercept.NewHttpContext()
	ctxNil.Store(ctxKeyMatch, 0)
	recNil := httptest.NewRecorder()
	nfNil.Http(recNil, httptest.NewRequest(http.MethodGet, "/missing", nil), ctxNil)
	if recNil.Code != http.StatusNotFound {
		t.Fatalf("404 nil content: code=%d", recNil.Code)
	}
}

func TestRegisterReturnHandlerConcurrent(t *testing.T) {
	prev := retAdaptersPtr.Load()
	t.Cleanup(func() { retAdaptersPtr.Store(prev) })

	RegisterReturnHandler(nil)

	var wg sync.WaitGroup
	adapter := &testRetAdapter{}
	typ := reflect.TypeOf(adapter)
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			RegisterReturnHandler(adapter)
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_ = hasRetAdapter(typ)
			}
		}()
	}
	wg.Wait()

	if !hasRetAdapter(typ) {
		t.Fatal("expected testRetAdapter type to be registered")
	}
}
