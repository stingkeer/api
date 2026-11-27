package http

import (
	"reflect"
	"sync"

	"go.aew.app/api.v1/def"
)

type ErrorHandler func(err interface{}) interface{}

var (
	errorsMu  sync.RWMutex
	errorsMap = make(map[reflect.Type]ErrorHandler)
)

func lookupErrorHandler(err any) (ErrorHandler, any, bool) {
	if err == nil {
		return nil, nil, false
	}

	errorsMu.RLock()
	defer errorsMu.RUnlock()

	if len(errorsMap) == 0 {
		return nil, nil, false
	}

	if h, ok := errorsMap[reflect.TypeOf(err)]; ok {
		return h, err, true
	}

	// Support wrapped errors (fmt.Errorf("...: %w", customErr) and errors.Join).
	if e, ok := err.(error); ok {
		return findWrappedHandlerLocked(e)
	}
	return nil, nil, false
}

func findWrappedHandlerLocked(err error) (ErrorHandler, any, bool) {
	switch u := err.(type) {
	case interface{ Unwrap() error }:
		for inner := u.Unwrap(); inner != nil; {
			if h, ok := errorsMap[reflect.TypeOf(inner)]; ok {
				return h, inner, true
			}
			if h, target, ok := findWrappedHandlerLocked(inner); ok {
				return h, target, true
			}
			return nil, nil, false
		}
	case interface{ Unwrap() []error }:
		for _, inner := range u.Unwrap() {
			if inner == nil {
				continue
			}
			if h, ok := errorsMap[reflect.TypeOf(inner)]; ok {
				return h, inner, true
			}
			if h, target, ok := findWrappedHandlerLocked(inner); ok {
				return h, target, true
			}
		}
	}
	return nil, nil, false
}

func handleError(err any) interface{} {
	if h, target, ok := lookupErrorHandler(err); ok {
		return h(target)
	}
	if v, b := err.(string); b {
		return def.NewError(v)
	}
	if v, b := err.(error); b {
		return def.NewError(v.Error())
	}
	return ""
}

func RegisterErrorHandler(p reflect.Type, handler ErrorHandler) {
	if p == nil || handler == nil {
		return
	}
	errorsMu.Lock()
	errorsMap[p] = handler
	errorsMu.Unlock()
}
