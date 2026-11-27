package http

import (
	"reflect"
	"sync"
	"sync/atomic"

	"go.aew.app/api.v1/def"
)

var (
	retAdaptersMu  sync.Mutex
	retAdaptersPtr atomic.Pointer[map[reflect.Type]struct{}]
)

func init() {
	empty := make(map[reflect.Type]struct{})
	retAdaptersPtr.Store(&empty)
}

func RegisterReturnHandler(ret def.RetAdapter) {
	if ret == nil {
		return
	}
	types := ret.Register()
	if len(types) == 0 {
		return
	}

	retAdaptersMu.Lock()
	defer retAdaptersMu.Unlock()

	cur := retAdaptersPtr.Load()
	next := make(map[reflect.Type]struct{}, len(*cur)+len(types))
	for k := range *cur {
		next[k] = struct{}{}
	}
	for _, m := range types {
		if m != nil {
			next[m] = struct{}{}
		}
	}
	retAdaptersPtr.Store(&next)
}

func hasRetAdapter(typ reflect.Type) bool {
	if typ == nil {
		return false
	}
	m := retAdaptersPtr.Load()
	if m == nil {
		return false
	}
	_, ok := (*m)[typ]
	return ok
}
