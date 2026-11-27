package dwarf

import (
	"debug/gosym"
	"strings"
	"sync"
)

// excludeMu guards the package-level default exclude map for backwards
// compatibility with package-level helpers. New DwarfMaker instances maintain
// their own exclude sets merged with this baseline.
var excludeMu sync.RWMutex

// exclude lists stdlib top-level package names. A DWARF symbol whose package
// path starts with one of these is skipped when indexing — stdlib functions
// are never framework handlers, and skipping them keeps the index small.
//
// NOTE: whole-domain entries (golang.org, google.golang.org, gorm.io,
// gvisor.dev) were removed — they silently made handlers defined in those
// dependency libraries unfindable. Third-party modules must never be
// excluded: module names always carry a dot in the first path segment, but
// "main" and closure suffixes parse to dotless names too, so a dot-based
// stdlib heuristic would misclassify them.
var exclude = map[string]interface{}{
	"bufio":     nil,
	"fmt":       nil,
	"strconv":   nil,
	"os":        nil,
	"net":       nil,
	"errors":    nil,
	"http":      nil,
	"context":   nil,
	"io":        nil,
	"sync":      nil,
	"testing":   nil,
	"reflect":   nil,
	"regexp":    nil,
	"runtime":   nil,
	"syscall":   nil,
	"sort":      nil,
	"math":      nil,
	"internal":  nil,
	"unicode":   nil,
	"text":      nil,
	"log":       nil,
	"hash":      nil,
	"flag":      nil,
	"html":      nil,
	"heap":      nil,
	"test":      nil,
	"go":        nil,
	"bytes":     nil,
	"time":      nil,
	"strings":   nil,
	"compress":  nil,
	"encoding":  nil,
	"debug":     nil,
	"path":      nil,
	"crypto":    nil,
	"embed":     nil,
	"database":  nil,
	"slices":    nil,
	"maps":      nil,
	"mime":      nil,
	"weak":      nil,
	"cmp":       nil,
	"unique":    nil,
	"container": nil,
	"vendor":    nil,
	"archive":   nil,
	"iter":      nil,
	"structs":   nil,
}

func isRuntimePackage(pkg string) bool {
	if strings.HasPrefix(pkg, "type..") || strings.HasPrefix(pkg, "type:") {
		return true
	}
	sym := gosym.Sym{
		Name: pkg,
	}
	pkg = sym.PackageName()
	// Empty package names (closures like pkg.F.func1, or symbols gosym
	// cannot decompose) must be indexed: function literals are the most
	// common handler shape.
	if pkg == "" {
		return false
	}
	top := pkg
	if index := strings.Index(pkg, "/"); index > 0 {
		top = pkg[:index]
	}
	excludeMu.RLock()
	_, b := exclude[top]
	excludeMu.RUnlock()
	return b
}

// packageOfSymbol extracts the Go package import path from a runtime or DWARF
// function symbol name, handling closures, method expressions, method values
// (-fm), generic type arguments ([...], [go.shape.int]), and URL-escaped dots
// in the final path segment (e.g. go.aew.app/api%2ev1.Func -> go.aew.app/api.v1).
func packageOfSymbol(sym string) string {
	if sym == "" || strings.HasPrefix(sym, "type..") || strings.HasPrefix(sym, "type:") {
		return ""
	}
	// Strip generic type arguments first so slashes inside [pkg/T] do not
	// confuse last-slash detection.
	s := sym
	if bracket := strings.IndexByte(s, '['); bracket >= 0 {
		s = s[:bracket]
	}
	slash := strings.LastIndexByte(s, '/')
	searchStart := 0
	if slash >= 0 {
		searchStart = slash + 1
	}
	dot := strings.IndexByte(s[searchStart:], '.')
	if dot <= 0 {
		return ""
	}
	pkg := s[:searchStart+dot]
	if strings.Contains(pkg, "%2e") || strings.Contains(pkg, "%2E") {
		pkg = strings.ReplaceAll(pkg, "%2e", ".")
		pkg = strings.ReplaceAll(pkg, "%2E", ".")
	}
	return pkg
}
