package dwarf

import (
	"debug/gosym"
	"regexp"
	"sync"
)

var (
	includeMu    sync.RWMutex
	includeRegex = []string{
		"^go.aew.app/.+$",
	}
	compiledIncludeCache sync.Map // string -> *regexp.Regexp
)

func compileCachedRegex(pattern string) *regexp.Regexp {
	if v, ok := compiledIncludeCache.Load(pattern); ok {
		return v.(*regexp.Regexp)
	}
	re := regexp.MustCompile(pattern)
	compiledIncludeCache.Store(pattern, re)
	return re
}

func isInclude(pkg string) bool {
	sym := gosym.Sym{
		Name: pkg,
	}
	pkgName := sym.PackageName()
	if pkgName == "" {
		pkgName = packageOfSymbol(pkg)
	}
	includeMu.RLock()
	patterns := make([]string, len(includeRegex))
	copy(patterns, includeRegex)
	includeMu.RUnlock()

	for _, pattern := range patterns {
		if compileCachedRegex(pattern).MatchString(pkgName) {
			return false
		}
	}
	return true
}
