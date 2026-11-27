package def

import (
	"io"
	"reflect"
)

type Adapter interface {
	Mapper(param *ParamWarp) reflect.Value
	Register() []reflect.Type
}

// DeferredAdapter is an optional interface implemented by parameter adapters
// that must run only after all regular parameters have been bound and validated
// (for example, WebSocket protocol upgrade).
type DeferredAdapter interface {
	Deferred() bool
}

// CallAbort may be panicked by a parameter adapter to short-circuit handler
// invocation and return Response directly (for example HTTP 426 Upgrade Required).
type CallAbort struct {
	Response any
}

type RetAdapter interface {
	ContentType
	Return() io.Reader
	Register() []reflect.Type
}
