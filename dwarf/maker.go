package dwarf

import (
	"debug/dwarf"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

type (
	Mode       int
	Params     []string
	FilterMode struct {
		mode Mode
		fn   func(pkg string) bool
	}
)

func (f *FilterMode) Mode() Mode {
	return f.mode
}

const (
	RuntimePackageMode Mode = 1
	IncludeMode        Mode = 2
)

var (
	RuntimeExclude = FilterMode{fn: isRuntimePackage, mode: RuntimePackageMode}
	SelfInclude    = FilterMode{fn: isInclude, mode: IncludeMode}
)

// globalStaticMeta allows compile-time generators or explicit caller hooks to
// register parameter names ahead of time, bypassing DWARF and AST parsing.
var globalStaticMeta sync.Map // string (runtime func name) -> Params

// RegisterFuncMeta registers explicit parameter names for fn in the global
// registry. LookFun checks this registry before DWARF or source parsing, so
// registered handlers work even in stripped (-ldflags="-s -w") binaries.
func RegisterFuncMeta(fn any, params ...string) error {
	if fn == nil {
		return errors.New("no func type")
	}
	v := reflect.ValueOf(fn)
	if v.Kind() != reflect.Func {
		return errors.New("no func type")
	}
	rf := runtime.FuncForPC(v.Pointer())
	if rf == nil {
		return errors.New("not find func in runtime")
	}
	cp := make(Params, len(params))
	copy(cp, params)
	globalStaticMeta.Store(rf.Name(), cp)
	return nil
}

// dwarfAnchor is a non-inlined function used to calibrate the ASLR slide
// between runtime PCs (runtime.FuncForPC().Entry()) and static DWARF
// AttrLowpc addresses within the current executable.
//
//go:noinline
func dwarfAnchor() {}

type cuBucket struct {
	offsets []dwarf.Offset
	parsed  bool
}

type subInfo struct {
	name   string
	params Params
}

type paramInfo struct {
	name         string
	isReturn     bool
	isArtificial bool
}

type DwarfMaker struct {
	mu            sync.RWMutex
	exePath       string
	data          *dwarf.Data
	cus           map[string]*cuBucket
	parsedOffsets map[dwarf.Offset]bool
	debug         map[string]Params
	byPC          map[uint64]Params
	staticMeta    map[string]Params
	usedMode      FilterMode
	extraExclude  map[string]struct{}
	extraInclude  []*regexp.Regexp

	// ASLR slide calibration for matching runtime PCs to static DWARF AttrLowpc.
	slideChecked bool
	hasSlide     bool
	aslrSlide    uint64
	anchorName   string
	anchorLowPC  uint64
	hasAnchorPC  bool

	// noDwarf is set when the executable carries no usable DWARF section
	// (e.g. Go 1.24+ test/run binaries or -ldflags="-w" builds). LookFun then
	// falls back to parsing parameter names from the Go source.
	noDwarf bool
}

func (h *DwarfMaker) UsedMode() FilterMode {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.usedMode
}

func NewDwarfMakerWithMode(mode FilterMode) *DwarfMaker {
	return &DwarfMaker{
		cus:           make(map[string]*cuBucket, 64),
		parsedOffsets: make(map[dwarf.Offset]bool, 16),
		debug:         make(map[string]Params, 64),
		byPC:          make(map[uint64]Params, 64),
		staticMeta:    make(map[string]Params),
		extraExclude:  make(map[string]struct{}),
		usedMode:      mode,
	}
}

func NewDwarfMaker() *DwarfMaker {
	return NewDwarfMakerWithMode(RuntimeExclude)
}

func (h *DwarfMaker) AddExclude(pkg string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.extraExclude == nil {
		h.extraExclude = make(map[string]struct{})
	}
	if _, exists := h.extraExclude[pkg]; exists {
		return false
	}
	excludeMu.RLock()
	_, inDefault := exclude[pkg]
	excludeMu.RUnlock()
	if inDefault {
		return false
	}
	h.extraExclude[pkg] = struct{}{}
	return true
}

func (h *DwarfMaker) AddIncludeRegex(pkg string) bool {
	re := compileCachedRegex(pkg)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.extraInclude = append(h.extraInclude, re)
	return true
}

// RegisterFuncMeta registers explicit parameter names for fn on this
// DwarfMaker instance.
func (h *DwarfMaker) RegisterFuncMeta(fn any, params ...string) error {
	if fn == nil {
		return errors.New("no func type")
	}
	v := reflect.ValueOf(fn)
	if v.Kind() != reflect.Func {
		return errors.New("no func type")
	}
	rf := runtime.FuncForPC(v.Pointer())
	if rf == nil {
		return errors.New("not find func in runtime")
	}
	cp := make(Params, len(params))
	copy(cp, params)
	h.mu.Lock()
	if h.staticMeta == nil {
		h.staticMeta = make(map[string]Params)
	}
	h.staticMeta[rf.Name()] = cp
	h.mu.Unlock()
	return nil
}

func (h *DwarfMaker) SetFilterMode(mode FilterMode) {
	h.mu.Lock()
	h.usedMode = mode
	h.mu.Unlock()
}

// Release drops the underlying *dwarf.Data sections to reclaim memory once all
// routes have been registered, while retaining already-resolved symbol entries.
func (h *DwarfMaker) Release() {
	h.mu.Lock()
	h.data = nil
	h.mu.Unlock()
}

func resolveExecutablePath(exe *string) (string, error) {
	if exe != nil && *exe != "" {
		return *exe, nil
	}
	path, err := os.Executable()
	if err != nil || path == "" {
		return "", errors.New("DwarfMaker load path == nil")
	}
	return path, nil
}

// Init opens the executable's minimal DWARF sections and builds a lightweight
// top-level CompileUnit index (skipping all CU children). Individual packages
// are parsed lazily on demand when LookFun queries a function in them.
func (h *DwarfMaker) Init(exe *string) {
	now := time.Now()

	h.mu.Lock()
	defer h.mu.Unlock()

	h.data = nil
	h.cus = make(map[string]*cuBucket, 64)
	h.parsedOffsets = make(map[dwarf.Offset]bool, 16)
	h.debug = make(map[string]Params, 64)
	h.byPC = make(map[uint64]Params, 64)
	h.noDwarf = false
	h.slideChecked = false
	h.hasSlide = false
	h.aslrSlide = 0
	h.hasAnchorPC = false
	h.anchorLowPC = 0

	path, err := resolveExecutablePath(exe)
	if err != nil {
		h.noDwarf = true
		log.Printf("DwarfMaker: DWARF unavailable (%v), falling back to source parsing", err)
		return
	}
	h.exePath = path
	fmt.Printf("system [%s/%s] %s\n", runtime.GOOS, runtime.GOARCH, path)

	data, err := openMinimalDWARF(path)
	if err != nil {
		h.noDwarf = true
		log.Printf("DwarfMaker: DWARF unavailable (%v), falling back to source parsing", err)
		return
	}

	// Index only top-level CompileUnit offsets, skipping every CU's children.
	reader := data.Reader()
	cuCount := 0
	for entry, rerr := reader.Next(); entry != nil; entry, rerr = reader.Next() {
		if rerr != nil {
			break
		}
		if entry.Tag == dwarf.TagCompileUnit {
			cuName, _ := entry.Val(dwarf.AttrName).(string)
			b := h.cus[cuName]
			if b == nil {
				b = &cuBucket{}
				h.cus[cuName] = b
			}
			b.offsets = append(b.offsets, entry.Offset)
			cuCount++
		}
		if entry.Children {
			reader.SkipChildren()
		}
	}

	if cuCount == 0 {
		h.noDwarf = true
		log.Printf("DwarfMaker: no usable DWARF entries, falling back to source parsing")
		return
	}

	h.data = data
	log.Printf("DwarfMaker init use %s cus %d", time.Since(now), cuCount)
}

func (h *DwarfMaker) shouldSkipSymbolLocked(symName string) bool {
	if symName == "" {
		return true
	}
	if strings.HasPrefix(symName, "type..") || strings.HasPrefix(symName, "type:") {
		return true
	}
	switch h.usedMode.mode {
	case RuntimePackageMode:
		if h.usedMode.fn != nil && h.usedMode.fn(symName) {
			return true
		}
		if len(h.extraExclude) > 0 {
			pkg := packageOfSymbol(symName)
			if pkg != "" {
				top := pkg
				if idx := strings.IndexByte(pkg, '/'); idx > 0 {
					top = pkg[:idx]
				}
				if _, ok := h.extraExclude[top]; ok {
					return true
				}
				if _, ok := h.extraExclude[pkg]; ok {
					return true
				}
			}
		}
		return false
	case IncludeMode:
		if h.usedMode.fn != nil && !h.usedMode.fn(symName) {
			return false
		}
		if len(h.extraInclude) > 0 {
			pkg := packageOfSymbol(symName)
			for _, re := range h.extraInclude {
				if re.MatchString(pkg) {
					return false
				}
			}
		}
		return true
	default:
		if h.usedMode.fn != nil {
			return h.usedMode.fn(symName)
		}
		return false
	}
}

func isSelfExecutable(path string) bool {
	if path == "" {
		return true
	}
	self, err := os.Executable()
	if err != nil {
		return false
	}
	if path == self {
		return true
	}
	fi1, err1 := os.Stat(path)
	fi2, err2 := os.Stat(self)
	if err1 != nil || err2 != nil {
		return false
	}
	return os.SameFile(fi1, fi2)
}

func (h *DwarfMaker) ensureSlideLocked() {
	if h.slideChecked {
		return
	}
	h.slideChecked = true
	if h.data == nil || !isSelfExecutable(h.exePath) {
		return
	}
	anchorPC := reflect.ValueOf(dwarfAnchor).Pointer()
	rf := runtime.FuncForPC(anchorPC)
	if rf == nil {
		return
	}
	h.anchorName = rf.Name()
	anchorPkg := packageOfSymbol(h.anchorName)
	h.parsePackageLocked(anchorPkg)
	if h.hasAnchorPC {
		h.aslrSlide = uint64(rf.Entry()) - h.anchorLowPC
		h.hasSlide = true
	}
}

func (h *DwarfMaker) parsePackageLocked(pkg string) {
	if h.data == nil || pkg == "" {
		return
	}
	b := h.cus[pkg]
	if b == nil || b.parsed {
		return
	}
	for _, off := range b.offsets {
		h.parseCULocked(off)
	}
	b.parsed = true
}

func (h *DwarfMaker) parseCULocked(offset dwarf.Offset) {
	if h.data == nil || h.parsedOffsets[offset] {
		return
	}
	h.parsedOffsets[offset] = true

	r := h.data.Reader()
	r.Seek(offset)
	cu, err := r.Next()
	if err != nil || cu == nil || cu.Tag != dwarf.TagCompileUnit || !cu.Children {
		return
	}

	abstractSubs := make(map[dwarf.Offset]subInfo)
	abstractParams := make(map[dwarf.Offset]paramInfo)

	for {
		ce, cerr := r.Next()
		if cerr != nil || ce == nil || ce.Tag == 0 {
			break
		}
		if ce.Tag != dwarf.TagSubprogram {
			if ce.Children {
				r.SkipChildren()
			}
			continue
		}

		name, _ := ce.Val(dwarf.AttrName).(string)
		lowPC, hasLowPC := ce.Val(dwarf.AttrLowpc).(uint64)
		subOrigin, hasSubOrigin := ce.Val(dwarf.AttrAbstractOrigin).(dwarf.Offset)

		var params Params
		if ce.Children {
			for {
				pe, perr := r.Next()
				if perr != nil || pe == nil || pe.Tag == 0 {
					break
				}
				if pe.Tag == dwarf.TagFormalParameter {
					pi := h.decodeFormalParamLocked(pe, abstractParams)
					if !hasLowPC {
						abstractParams[pe.Offset] = pi
					}
					if !pi.isReturn && !pi.isArtificial {
						params = append(params, pi.name)
					}
				}
				if pe.Children {
					// Skip nested InlinedSubroutine / LexDwarfBlock subtrees so
					// inlined callee parameters never pollute the outer func.
					r.SkipChildren()
				}
			}
		}

		if hasSubOrigin {
			originInfo, ok := abstractSubs[subOrigin]
			if !ok {
				originInfo = h.readAbstractSubLocked(subOrigin)
			}
			if name == "" {
				name = originInfo.name
			}
			if len(params) == 0 && len(originInfo.params) > 0 {
				params = originInfo.params
			}
		}

		if !hasLowPC {
			abstractSubs[ce.Offset] = subInfo{name: name, params: params}
		}

		// Record anchor lowPC regardless of filter mode so ASLR calibration works
		// even under custom SelfInclude rules.
		if hasLowPC && h.anchorName != "" && name == h.anchorName {
			h.anchorLowPC = lowPC
			h.hasAnchorPC = true
		}

		if name == "" || h.shouldSkipSymbolLocked(name) {
			continue
		}

		if params == nil {
			params = Params{}
		}
		if hasLowPC {
			h.byPC[lowPC] = params
			// Prefer concrete subprogram params over abstract ones.
			h.debug[name] = params
		} else if _, exists := h.debug[name]; !exists {
			h.debug[name] = params
		}
	}
}

func (h *DwarfMaker) decodeFormalParamLocked(pe *dwarf.Entry, localCache map[dwarf.Offset]paramInfo) paramInfo {
	var pi paramInfo
	if n, ok := pe.Val(dwarf.AttrName).(string); ok {
		pi.name = n
	}
	if vp, ok := pe.Val(dwarf.AttrVarParam).(bool); ok && vp {
		pi.isReturn = true
	}
	if art, ok := pe.Val(dwarf.AttrArtificial).(bool); ok && art {
		pi.isArtificial = true
	}
	if ao, ok := pe.Val(dwarf.AttrAbstractOrigin).(dwarf.Offset); ok {
		origin, found := localCache[ao]
		if !found {
			origin = h.readAbstractParamLocked(ao)
		}
		if pi.name == "" {
			pi.name = origin.name
		}
		if origin.isReturn {
			pi.isReturn = true
		}
		if origin.isArtificial {
			pi.isArtificial = true
		}
	}
	if pi.name == ".dict" {
		pi.isArtificial = true
	}
	return pi
}

func (h *DwarfMaker) readAbstractParamLocked(off dwarf.Offset) paramInfo {
	if h.data == nil {
		return paramInfo{}
	}
	sr := h.data.Reader()
	sr.Seek(off)
	e, err := sr.Next()
	if err != nil || e == nil {
		return paramInfo{}
	}
	var pi paramInfo
	if n, ok := e.Val(dwarf.AttrName).(string); ok {
		pi.name = n
	}
	if vp, ok := e.Val(dwarf.AttrVarParam).(bool); ok && vp {
		pi.isReturn = true
	}
	if art, ok := e.Val(dwarf.AttrArtificial).(bool); ok && art {
		pi.isArtificial = true
	}
	if pi.name == ".dict" {
		pi.isArtificial = true
	}
	return pi
}

func (h *DwarfMaker) readAbstractSubLocked(off dwarf.Offset) subInfo {
	if h.data == nil {
		return subInfo{}
	}
	sr := h.data.Reader()
	sr.Seek(off)
	e, err := sr.Next()
	if err != nil || e == nil || e.Tag != dwarf.TagSubprogram {
		return subInfo{}
	}
	info := subInfo{}
	info.name, _ = e.Val(dwarf.AttrName).(string)
	if e.Children {
		for {
			pe, perr := sr.Next()
			if perr != nil || pe == nil || pe.Tag == 0 {
				break
			}
			if pe.Tag == dwarf.TagFormalParameter {
				pi := h.decodeFormalParamLocked(pe, nil)
				if !pi.isReturn && !pi.isArtificial {
					info.params = append(info.params, pi.name)
				}
			}
			if pe.Children {
				sr.SkipChildren()
			}
		}
	}
	return info
}

func buildMethodMeta(fName string, params Params, tp reflect.Type) *MethodMeta {
	numIn := tp.NumIn()
	n := len(params)
	if n > numIn {
		n = numIn
	}
	args := make([]ArgsMeta, 0, n)
	for i := 0; i < n; i++ {
		args = append(args, ArgsMeta{
			Order: i,
			Name:  params[i],
			Typ:   tp.In(i),
		})
	}
	return &MethodMeta{
		MethodName: fName,
		Args:       args,
	}
}

func (h *DwarfMaker) lookupCachedLocked(fName string, staticPC uint64, usePC bool) (Params, bool) {
	if usePC {
		if params, ok := h.byPC[staticPC]; ok {
			return params, true
		}
	}
	if params, ok := h.debug[fName]; ok {
		return params, true
	}
	// Fallback for stenciled generics when PC lookup is unavailable (e.g. external API_DLL).
	if strings.HasSuffix(fName, "[...]") {
		prefix := strings.TrimSuffix(fName, "...]")
		for k, params := range h.debug {
			if strings.HasPrefix(k, prefix) {
				return params, true
			}
		}
	}
	return nil, false
}

func (h *DwarfMaker) LookFun(inf interface{}) (*MethodMeta, error) {
	if inf == nil {
		return nil, errors.New("no func type")
	}
	v := reflect.ValueOf(inf)
	if v.Kind() != reflect.Func {
		return nil, errors.New("no func type")
	}
	pc := v.Pointer()
	rf := runtime.FuncForPC(pc)
	if rf == nil {
		return nil, errors.New("not find func in runtime")
	}
	fName := rf.Name()
	tp := v.Type()

	// 0. Explicit / compile-time static registry (works even in -s -w builds).
	if val, ok := globalStaticMeta.Load(fName); ok {
		return buildMethodMeta(fName, val.(Params), tp), nil
	}
	h.mu.RLock()
	if params, ok := h.staticMeta[fName]; ok {
		h.mu.RUnlock()
		return buildMethodMeta(fName, params, tp), nil
	}
	noDwarf := h.noDwarf
	exePath := h.exePath
	hasData := h.data != nil
	hasCached := len(h.debug) > 0 || len(h.byPC) > 0
	h.mu.RUnlock()

	if noDwarf || (!hasData && !hasCached) {
		return lookFunFromSource(pc, fName, tp, exePath)
	}

	entryPC := uint64(rf.Entry())

	h.mu.Lock()
	defer h.mu.Unlock()

	h.ensureSlideLocked()
	staticPC := entryPC - h.aslrSlide

	// 1. Check already-parsed cache.
	if params, ok := h.lookupCachedLocked(fName, staticPC, h.hasSlide); ok {
		return buildMethodMeta(fName, params, tp), nil
	}

	// 2. Lazy-parse only the CompileUnit matching this function's package.
	pkg := packageOfSymbol(fName)
	h.parsePackageLocked(pkg)
	if params, ok := h.lookupCachedLocked(fName, staticPC, h.hasSlide); ok {
		return buildMethodMeta(fName, params, tp), nil
	}

	// 3. Cross-package method values (-fm) or generic instantiations may live
	// in the caller's CU rather than the defining type's CU. SeekPC jumps
	// straight to the exact owning CU.
	if h.hasSlide && h.data != nil {
		r := h.data.Reader()
		if cu, err := r.SeekPC(staticPC); err == nil && cu != nil {
			h.parseCULocked(cu.Offset)
			if params, ok := h.lookupCachedLocked(fName, staticPC, true); ok {
				return buildMethodMeta(fName, params, tp), nil
			}
		}
	}

	// 4. Last-resort fallback when ASLR slide is unavailable (e.g. external API_DLL):
	// lazily scan remaining non-excluded CUs until found.
	if !h.hasSlide && h.data != nil {
		for cuName, bucket := range h.cus {
			if bucket.parsed {
				continue
			}
			if h.usedMode.mode == RuntimePackageMode && isRuntimePackage(cuName+"._") {
				continue
			}
			h.parsePackageLocked(cuName)
			if params, ok := h.lookupCachedLocked(fName, staticPC, false); ok {
				return buildMethodMeta(fName, params, tp), nil
			}
		}
	}

	return nil, fmt.Errorf("not find %s in dwarf (cus=%d, parsed=%d)", fName, len(h.cus), len(h.debug))
}

// lookFunFromSource resolves parameter names by parsing the function's
// source file with go/ast. It is the fallback for executables that carry no
// DWARF section — notably test/run binaries built by Go 1.24+, where DWARF is
// stripped by default.
func lookFunFromSource(pc uintptr, fName string, tp reflect.Type, exePath string) (*MethodMeta, error) {
	fn := runtime.FuncForPC(pc)
	if fn == nil {
		return nil, fmt.Errorf("not find %s in runtime", fName)
	}
	isMethodValue := strings.HasSuffix(fName, "-fm")
	file, line := fn.FileLine(pc)

	// Method values (obj.Method -> (*T).Method-fm) are compiler-generated
	// wrappers whose FileLine points to <autogenerated>:1. Look up the
	// underlying method in the binary's gopclntab to locate its real source.
	if (file == "" || file == "<autogenerated>") && isMethodValue {
		path := exePath
		if path == "" {
			path, _ = os.Executable()
		}
		origName := strings.TrimSuffix(fName, "-fm")
		if f, l, ok := lookupPclntabFunc(path, origName); ok {
			file, line = f, l
		}
	}

	if file == "" || file == "<autogenerated>" {
		return nil, fmt.Errorf("no source location for %s (binary stripped of pclntab or autogenerated wrapper)", fName)
	}
	src := loadSource(file)
	if src == nil {
		return nil, fmt.Errorf(
			"source %s for %s is not readable on this machine and the binary carries no DWARF "+
				"(common for Go 1.24+ test binaries or -trimpath builds). Handlers defined in "+
				"dependency libraries resolve through the module cache: run where sources "+
				"are available, or rebuild with -ldflags=-w=false, or set API_DLL",
			file, fName)
	}
	names, ok := collectParamNames(src.fset, src.file, line, isMethodValue)
	if !ok {
		return nil, fmt.Errorf("not find %s at %s:%d", fName, file, line)
	}
	return buildMethodMeta(fName, Params(names), tp), nil
}

// parsedSource is a cached parse result for one source file.
type parsedSource struct {
	fset *token.FileSet
	file *ast.File
}

// sourceCache caches parsed files (and misses, as nil) across LookFun calls:
// route registration looks up many handlers in the same files, and module
// cache files are identical for the life of the process.
var sourceCache sync.Map // string -> *parsedSource (nil = known missing)

func loadSource(file string) *parsedSource {
	if v, ok := sourceCache.Load(file); ok {
		src, _ := v.(*parsedSource)
		return src
	}
	src := parseSourceBestEffort(file)
	if src != nil {
		sourceCache.Store(file, src)
	} else {
		// store untyped nil — a typed (*parsedSource)(nil) would compare
		// non-nil when loaded back into an interface
		sourceCache.Store(file, nil)
	}
	return src
}

func parseSourceBestEffort(file string) *parsedSource {
	for _, candidate := range sourceCandidates(file) {
		if _, err := os.Stat(candidate); err != nil {
			continue
		}
		fset := token.NewFileSet()
		astFile, err := parser.ParseFile(fset, candidate, nil, 0)
		if err != nil {
			continue
		}
		return &parsedSource{fset: fset, file: astFile}
	}
	return nil
}

// sourceCandidates returns every on-disk location a recorded source path may
// resolve to. The literal path covers dev machines (absolute paths into the
// module cache: /home/x/go/pkg/mod/github.com/lib@v1.0.0/h.go). For
// -trimpath builds the recorded path is module-relative
// (github.com/lib@v1.0.0/h.go), so the module cache is derived explicitly.
func sourceCandidates(file string) []string {
	out := []string{file}
	i := strings.IndexByte(file, '@')
	if i <= 0 {
		return out
	}
	rest := file[i+1:]
	j := strings.IndexByte(rest, '/')
	if j <= 0 {
		return out
	}
	mod, version, rel := file[:i], rest[:j], rest[j+1:]
	if cache := moduleCacheDir(); cache != "" {
		base := filepath.Join(cache, escapeModulePath(mod)+"@"+version)
		out = append(out,
			filepath.Join(base, filepath.FromSlash(rel)),
			// unescaped variant, in case the cache layout differs
			filepath.Join(cache, mod+"@"+version, filepath.FromSlash(rel)),
		)
	}
	return out
}

// moduleCacheDir locates the Go module cache: GOMODCACHE if set, otherwise
// the default <user cache dir>/go/pkg/mod.
func moduleCacheDir() string {
	if v := os.Getenv("GOMODCACHE"); v != "" {
		return v
	}
	if dir, err := os.UserCacheDir(); err == nil {
		return filepath.Join(dir, "go", "pkg", "mod")
	}
	return ""
}

// escapeModulePath applies the module cache's case-encoding: uppercase
// letters in module paths are stored as "!x" (github.com/Azure →
// github.com/!azure).
func escapeModulePath(mod string) string {
	if !strings.ContainsFunc(mod, func(c rune) bool { return c >= 'A' && c <= 'Z' }) {
		return mod
	}
	var b strings.Builder
	b.Grow(len(mod))
	for i := 0; i < len(mod); i++ {
		if c := mod[i]; c >= 'A' && c <= 'Z' {
			b.WriteByte('!')
			b.WriteByte(c + ('a' - 'A'))
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// collectParamNames finds the func declaration or literal whose `func` keyword
// starts at the given line and returns its parameter names in order. If no
// exact line match exists, it accepts the innermost function whose span covers
// the line (handles multi-line signatures).
//
// For method declarations (*ast.FuncDecl with Recv != nil):
//   - method expressions (isMethodValue == false) prepend receiver param(s)
//     so parameter indices match reflect.Type.In(i)
//   - method values (isMethodValue == true) omit the bound receiver
func collectParamNames(fset *token.FileSet, f *ast.File, line int, isMethodValue bool) ([]string, bool) {
	var (
		exact  []string
		inner  []string
		innerW = 1 << 30
		have   bool
	)
	extract := func(recv, params *ast.FieldList) []string {
		var out []string
		if recv != nil && !isMethodValue {
			out = append(out, fieldNames(recv)...)
		}
		out = append(out, fieldNames(params)...)
		return out
	}
	ast.Inspect(f, func(n ast.Node) bool {
		var recv, pl *ast.FieldList
		switch x := n.(type) {
		case *ast.FuncDecl:
			recv = x.Recv
			pl = x.Type.Params
		case *ast.FuncLit:
			pl = x.Type.Params
		default:
			return true
		}
		if pl == nil {
			return true
		}
		start := fset.Position(n.Pos()).Line
		end := fset.Position(n.End()).Line
		if start == line {
			if exact == nil {
				exact = extract(recv, pl)
				have = true
			}
			return false
		}
		if start <= line && line <= end {
			if w := end - start; w < innerW {
				innerW = w
				inner = extract(recv, pl)
				have = true
			}
		}
		return true
	})
	if !have {
		return nil, false
	}
	if exact != nil {
		return exact, true
	}
	return inner, true
}

func fieldNames(pl *ast.FieldList) []string {
	if pl == nil {
		return nil
	}
	var names []string
	for _, field := range pl.List {
		if len(field.Names) == 0 {
			// Unnamed parameter (e.g. func(string, id int)): preserve its
			// positional slot so subsequent parameter indices stay aligned
			// with reflect.Type.In(i).
			names = append(names, "")
			continue
		}
		for _, name := range field.Names {
			names = append(names, name.Name)
		}
	}
	return names
}
