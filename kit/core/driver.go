package core

import (
	"os"
	"strings"
	"sync"

	"go.aew.app/api.v1/def"
	"go.aew.app/api.v1/dwarf"
	"go.aew.app/api.v1/log"
)

var (
	makerMu   sync.Mutex
	maker     = dwarf.NewDwarfMaker()
	exePath   *string
	makerOnce = new(sync.Once)
)

// DefaultMaker returns the shared DwarfMaker used by route registration.
func DefaultMaker() *dwarf.DwarfMaker {
	makerMu.Lock()
	defer makerMu.Unlock()
	return maker
}

// SetMaker replaces the shared DwarfMaker used by route registration.
func SetMaker(m *dwarf.DwarfMaker) {
	if m == nil {
		return
	}
	makerMu.Lock()
	maker = m
	makerOnce = new(sync.Once)
	makerMu.Unlock()
}

// SetExePath overrides the executable path inspected by the default DwarfMaker
// before route registration initializes it.
func SetExePath(path string) {
	makerMu.Lock()
	p := path
	exePath = &p
	makerMu.Unlock()
}

func printArgs(args []dwarf.ArgsMeta) string {
	var s strings.Builder
	l := len(args) - 1
	for i, arg := range args {
		s.WriteString(arg.Name)
		if i != l {
			s.WriteString(",")
		}
	}
	return s.String()
}

func getInitializedMaker() *dwarf.DwarfMaker {
	makerMu.Lock()
	m := maker
	p := exePath
	once := makerOnce
	makerMu.Unlock()

	once.Do(func() {
		if p != nil && *p != "" {
			m.Init(p)
			return
		}
		if dll := os.Getenv("API_DLL"); dll == "" {
			m.Init(nil)
		} else {
			m.Init(&dll)
		}
	})
	return m
}
func _HttpM(method string, _ *def.Context) def.HttpMethod {
	return func(f interface{}, url string) def.Option {
		return &option{url: url, method: method, mi: &def.MethodInfo{}}
	}
}

func HttpM(method string, ctx *def.Context) def.HttpMethod {
	// NOTE: test-mode must be detected lazily (inside the returned closure),
	// because HttpM is bound to api.GET/api.POST... at package-init time.
	// Detecting it eagerly here locks every test binary into dummy mode before
	// testing.T.Setenv can take effect, which silently skips route registration.
	return func(f interface{}, url string) def.Option {
		if isTestMode() {
			return _HttpM(method, ctx)(f, url)
		}

		//init dwarf
		m := getInitializedMaker()
		entry := &def.Entry{
			Url:        url,
			HttpMethod: method,
			Fn:         f,
		}
		ctx.Match.Add(url, entry)
		findM, err := m.LookFun(entry.Fn)
		if err != nil {
			panic(err)
		}
		var args = make(map[string]dwarf.ArgsMeta)
		paramList := make([]dwarf.ArgsMeta, len(findM.Args))
		for _, arg := range findM.Args {
			args[arg.Name] = arg
			paramList[arg.Order] = arg
		}
		methodInfo := &def.MethodInfo{
			Method:     entry,
			MethodName: findM.MethodName,
			Param:      args,
			ParamList:  paramList,
		}
		ctx.Pool.Set(findM.MethodName, methodInfo)
		log.Infof("[%s] %s(%s) mapping url = %s", entry.HttpMethod, findM.MethodName, printArgs(findM.Args), entry.Url)
		op := option{url: url, method: method}
		op.SetMethod(methodInfo)
		op.SetContext(ctx)
		return &op
	}
}

func isTestMode() bool {
	if os.Getenv("API_TEST") == "1" {
		return false
	}
	args := os.Args
	if len(args) == 0 {
		return false
	}
	if strings.HasSuffix(args[0], ".test") {
		for _, _args := range args[1:] {
			if strings.HasPrefix(_args, "-test.") {
				return true
			}
		}
	}
	return false
}
