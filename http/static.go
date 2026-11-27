package http

import (
	"io/fs"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"go.aew.app/api.v1/def"
	"go.aew.app/api.v1/intercept"
)

var (
	DefaultStatic           = NewStatic()
	_             StaticOps = (*staticEntry)(nil)
)

type (
	StaticOps interface {
		Rewrite(orig string, replace string)
		DefaultFile(file string)
	}
	rewriteRule struct {
		orig    string
		re      *regexp.Regexp
		replace string
	}
	staticEntry struct {
		fs          http.FileSystem
		dirPath     string
		rewrites    []rewriteRule
		defaultFile string
	}
	staticRoute struct {
		pattern     string
		prefix      string   // fast-path prefix for "<prefix>*" patterns without interior wildcards
		hasPrefix   bool     // true when prefix fast-path is active
		segments    []string // pre-split segments for complex wildcard patterns
		hasWildcard bool
		entry       *staticEntry
	}
	StaticOption func(StaticOps)
)

// DefaultFile implements StaticOps.
func (s *staticEntry) DefaultFile(file string) {
	s.defaultFile = file
}

func StaticRewrite(orig string, replace string) StaticOption {
	return func(ops StaticOps) {
		ops.Rewrite(orig, replace)
	}
}

func StaticDefaultFile(file string) StaticOption {
	return func(ops StaticOps) {
		ops.DefaultFile(file)
	}
}

func (s *staticEntry) Rewrite(orig string, replace string) {
	re := regexp.MustCompile(orig)
	for i := range s.rewrites {
		if s.rewrites[i].orig == orig {
			s.rewrites[i].re = re
			s.rewrites[i].replace = replace
			return
		}
	}
	s.rewrites = append(s.rewrites, rewriteRule{
		orig:    orig,
		re:      re,
		replace: replace,
	})
}

func (s *staticEntry) openRegularFile(relPath string) (http.File, fs.FileInfo, bool) {
	if s.fs == nil {
		return nil, nil, false
	}
	cleanRel := path.Clean("/" + relPath)
	fullPath := path.Join(s.dirPath, cleanRel)

	f, err := s.fs.Open(fullPath)
	if err != nil {
		return nil, nil, false
	}
	d, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, false
	}
	if !d.IsDir() {
		return f, d, true
	}
	_ = f.Close()

	// Try index.html inside the matched directory.
	idxPath := path.Join(fullPath, "index.html")
	idxFile, err := s.fs.Open(idxPath)
	if err != nil {
		return nil, nil, false
	}
	idxInfo, err := idxFile.Stat()
	if err != nil || idxInfo.IsDir() {
		_ = idxFile.Close()
		return nil, nil, false
	}
	return idxFile, idxInfo, true
}

func (s *staticEntry) ServeHTTP(rw http.ResponseWriter, req *http.Request) bool {
	// Never mutate req.URL.Path in place so fallthrough to API routes sees the original path.
	reqPath := req.URL.Path
	if reqPath == "/" {
		reqPath = "/index.html"
	}

	// Apply precompiled rewrite rules in deterministic registration order.
	for _, rule := range s.rewrites {
		if loc := rule.re.FindStringIndex(reqPath); loc != nil {
			reqPath = reqPath[:loc[0]] + rule.replace + reqPath[loc[1]:]
		}
	}

	f, d, ok := s.openRegularFile(reqPath)
	if !ok && s.defaultFile != "" {
		f, d, ok = s.openRegularFile(s.defaultFile)
	}
	if !ok {
		return false
	}
	defer f.Close()

	http.ServeContent(rw, req, d.Name(), d.ModTime(), f)
	return true
}

func compileStaticRoute(pattern string, entry *staticEntry) staticRoute {
	r := staticRoute{
		pattern: pattern,
		entry:   entry,
	}
	segs := strings.Split(pattern, "/")
	wildcardIdx := -1
	for i, seg := range segs {
		if seg == "*" {
			wildcardIdx = i
			break
		}
	}
	if wildcardIdx < 0 {
		return r
	}
	r.hasWildcard = true
	if wildcardIdx == len(segs)-1 {
		// Trailing "/*" wildcard (the standard "/prefix/*", "/*", or "*" pattern):
		// strings.HasPrefix matches in O(len(prefix)) with zero allocations.
		r.prefix = strings.TrimSuffix(pattern, "*")
		r.hasPrefix = true
	} else {
		r.segments = segs
	}
	return r
}

func (r *staticRoute) match(reqPath string) bool {
	if !r.hasWildcard {
		return reqPath == r.pattern
	}
	if r.hasPrefix {
		return strings.HasPrefix(reqPath, r.prefix)
	}
	paths := strings.Split(reqPath, "/")
	for i, seg := range r.segments {
		if seg == "*" {
			return i < len(paths)
		}
		if i >= len(paths) || paths[i] != seg {
			return false
		}
	}
	return len(paths) == len(r.segments)
}

func compareStaticRoutes(a, b staticRoute) int {
	// Exact routes take precedence over wildcard routes.
	if a.hasWildcard != b.hasWildcard {
		if !a.hasWildcard {
			return -1
		}
		return 1
	}
	// Longer patterns (more specific prefixes) take precedence.
	if len(a.pattern) != len(b.pattern) {
		if len(a.pattern) > len(b.pattern) {
			return -1
		}
		return 1
	}
	return strings.Compare(a.pattern, b.pattern)
}

type Static struct {
	mu     sync.Mutex
	routes atomic.Pointer[[]staticRoute]
}

func NewStatic() *Static {
	s := &Static{}
	empty := make([]staticRoute, 0)
	s.routes.Store(&empty)
	return s
}

func (s *Static) Http(rw http.ResponseWriter, req *http.Request, ctx *intercept.HttpContext) bool {
	routesPtr := s.routes.Load()
	if routesPtr == nil {
		return false
	}
	reqPath := req.URL.Path
	for i := range *routesPtr {
		route := &(*routesPtr)[i]
		if route.match(reqPath) {
			if route.entry.ServeHTTP(rw, req) {
				ctx.SkipResponse()
				return true
			}
		}
	}
	return false
}

// HandleStatic mounts fileSystem at URL pattern path, rooted under dirPath inside fileSystem.
func (s *Static) HandleStatic(pattern, dirPath string, fileSystem http.FileSystem, sOps ...StaticOption) {
	entry := &staticEntry{
		fs:      fileSystem,
		dirPath: dirPath,
	}
	for _, op := range sOps {
		if op != nil {
			op(entry)
		}
	}
	compiled := compileStaticRoute(pattern, entry)

	s.mu.Lock()
	defer s.mu.Unlock()

	var cur []staticRoute
	if p := s.routes.Load(); p != nil {
		cur = *p
	}
	next := make([]staticRoute, 0, len(cur)+1)
	replaced := false
	for _, r := range cur {
		if r.pattern == pattern {
			next = append(next, compiled)
			replaced = true
		} else {
			next = append(next, r)
		}
	}
	if !replaced {
		next = append(next, compiled)
	}
	slices.SortStableFunc(next, compareStaticRoutes)
	s.routes.Store(&next)
}

func (s *Static) Order() def.HandlerOrder {
	return def.Handler_STATIC
}

// match matches reqPath against a pattern such as "/web/*" and returns whether it matched
// along with the remaining path suffix.
func (s *Static) match(reqPath string, reg string) (bool, string) {
	regs := strings.Split(reg, "/")
	paths := strings.Split(reqPath, "/")
	for i, r := range regs {
		if r == "*" {
			if i >= len(paths) {
				return false, ""
			}
			return true, strings.Join(paths[i:], "/")
		}
		if i >= len(paths) || paths[i] != r {
			return false, ""
		}
	}
	if len(paths) != len(regs) {
		return false, ""
	}
	return true, reqPath
}
