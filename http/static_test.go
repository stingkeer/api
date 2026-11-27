package http

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"go.aew.app/api.v1/intercept"
)

func TestStaticMatchBoundsAndSemantics(t *testing.T) {
	s := NewStatic()
	cases := []struct {
		pattern string
		path    string
		want    bool
	}{
		{"/a/b/c/*", "/", false},
		{"/a/b/c/*", "/a", false},
		{"/a/b/c/*", "/a/b", false},
		{"/a/b/c/*", "/a/b/c", false},
		{"/a/b/c/*", "/a/b/c/", true},
		{"/a/b/c/*", "/a/b/c/file.js", true},
		{"/web/*", "/web2/file.js", false},
		{"/web/*", "/web/hello.txt", true},
		{"/*", "/", true},
		{"/*", "/anything/here", true},
		{"*", "/anything", true},
		{"/favicon.ico", "/favicon.ico", true},
		{"/favicon.ico", "/favicon.ico/extra", false},
	}

	for _, tc := range cases {
		compiled := compileStaticRoute(tc.pattern, &staticEntry{})
		if got := compiled.match(tc.path); got != tc.want {
			t.Errorf("compiled(%q).match(%q): want %v, got %v", tc.pattern, tc.path, tc.want, got)
		}
		if got, _ := s.match(tc.path, tc.pattern); got != tc.want {
			t.Errorf("Static.match(%q, %q): want %v, got %v", tc.path, tc.pattern, tc.want, got)
		}
	}
}

func TestStaticCachingPathCleanAndNoMutation(t *testing.T) {
	modTime := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	memFS := fstest.MapFS{
		"public/hello.txt":      {Data: []byte("hello-static"), ModTime: modTime},
		"public/sub/index.html": {Data: []byte("<h1>sub</h1>"), ModTime: modTime},
		"secret.txt":            {Data: []byte("TOP-SECRET"), ModTime: modTime},
	}

	s := NewStatic()
	s.HandleStatic("/web/*", "public", http.FS(memFS), StaticRewrite("/web/", ""))

	t.Run("serves file with real ModTime and 304 Not Modified", func(t *testing.T) {
		ctx := intercept.NewHttpContext()
		req := httptest.NewRequest(http.MethodGet, "/web/hello.txt", nil)
		rec := httptest.NewRecorder()

		if !s.Http(rec, req, ctx) {
			t.Fatal("expected static handler to serve /web/hello.txt")
		}
		if rec.Code != http.StatusOK || rec.Body.String() != "hello-static" {
			t.Fatalf("unexpected response: code=%d body=%q", rec.Code, rec.Body.String())
		}
		if !ctx.IsSkipResponse() {
			t.Fatal("expected SkipResponse to be set")
		}
		lm := rec.Header().Get("Last-Modified")
		if lm == "" {
			t.Fatal("expected Last-Modified header")
		}

		// Conditional request must yield 304 Not Modified.
		req304 := httptest.NewRequest(http.MethodGet, "/web/hello.txt", nil)
		req304.Header.Set("If-Modified-Since", lm)
		rec304 := httptest.NewRecorder()
		if !s.Http(rec304, req304, intercept.NewHttpContext()) {
			t.Fatal("expected static handler to handle conditional request")
		}
		if rec304.Code != http.StatusNotModified {
			t.Fatalf("conditional status: want 304, got %d", rec304.Code)
		}
	})

	t.Run("prevents escaping dirPath via dot-dot traversal", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/web/../secret.txt", nil)
		rec := httptest.NewRecorder()
		if s.Http(rec, req, intercept.NewHttpContext()) {
			t.Fatalf("path traversal should not serve secret.txt (body=%q)", rec.Body.String())
		}
	})

	t.Run("serves index.html for directory", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/web/sub/", nil)
		rec := httptest.NewRecorder()
		if !s.Http(rec, req, intercept.NewHttpContext()) {
			t.Fatal("expected directory index.html to be served")
		}
		if rec.Body.String() != "<h1>sub</h1>" {
			t.Fatalf("unexpected index body: %q", rec.Body.String())
		}
	})

	t.Run("does not mutate req.URL.Path on miss", func(t *testing.T) {
		sRoot := NewStatic()
		sRoot.HandleStatic("/*", "public", http.FS(memFS))

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		rec := httptest.NewRecorder()
		if sRoot.Http(rec, req, intercept.NewHttpContext()) {
			t.Fatal("expected miss when public/index.html does not exist")
		}
		if req.URL.Path != "/" {
			t.Fatalf("req.URL.Path was mutated to %q", req.URL.Path)
		}
	})
}

func TestStaticSpecificityDefaultFileAndRewriteOrder(t *testing.T) {
	memFS := fstest.MapFS{
		"root/index.html":  {Data: []byte("root-spa")},
		"admin/index.html": {Data: []byte("admin-spa")},
		"admin/app.js":     {Data: []byte("console.log('v2')")},
	}

	s := NewStatic()
	// Register generic catch-all BEFORE more specific prefix to verify deterministic priority.
	s.HandleStatic("/*", "root", http.FS(memFS), StaticDefaultFile("index.html"))
	s.HandleStatic("/admin/*", "admin", http.FS(memFS),
		StaticRewrite("/admin/", "/v1/"),
		StaticRewrite("/v1/", ""),
		StaticDefaultFile("index.html"),
	)

	rec := httptest.NewRecorder()
	if !s.Http(rec, httptest.NewRequest(http.MethodGet, "/admin/app.js", nil), intercept.NewHttpContext()) {
		t.Fatal("expected /admin/app.js to match")
	}
	if rec.Body.String() != "console.log('v2')" {
		t.Fatalf("body: want app.js content, got %q", rec.Body.String())
	}

	// SPA fallback inside /admin/*.
	rec2 := httptest.NewRecorder()
	if !s.Http(rec2, httptest.NewRequest(http.MethodGet, "/admin/users/42", nil), intercept.NewHttpContext()) {
		t.Fatal("expected /admin/users/42 to fall back to admin/index.html")
	}
	if rec2.Body.String() != "admin-spa" {
		t.Fatalf("fallback body: want admin-spa, got %q", rec2.Body.String())
	}
}

func TestStaticInvalidRewritePanicsAtRegistration(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("expected invalid regex to panic at registration time")
		}
	}()
	s := NewStatic()
	s.HandleStatic("/bad/*", "", http.FS(fstest.MapFS{}), StaticRewrite("[invalid", ""))
}

func TestStaticConcurrentRegisterAndServe(t *testing.T) {
	memFS := fstest.MapFS{"a.txt": {Data: []byte("ok")}}
	s := NewStatic()
	s.HandleStatic("/s/*", "", http.FS(memFS), StaticRewrite("/s/", ""))

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			s.HandleStatic("/s/*", "", http.FS(memFS), StaticRewrite("/s/", ""))
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				rec := httptest.NewRecorder()
				_ = s.Http(rec, httptest.NewRequest(http.MethodGet, "/s/a.txt", nil), intercept.NewHttpContext())
			}
		}()
	}
	wg.Wait()
}
