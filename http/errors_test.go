package http

import (
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"

	"go.aew.app/api.v1/def"
)

type customErr struct {
	msg string
}

func (e customErr) Error() string { return e.msg }

func resetErrorsMap(t *testing.T) {
	t.Helper()
	errorsMu.Lock()
	prev := errorsMap
	errorsMap = make(map[reflect.Type]ErrorHandler)
	errorsMu.Unlock()
	t.Cleanup(func() {
		errorsMu.Lock()
		errorsMap = prev
		errorsMu.Unlock()
	})
}

func TestHandleErrorExactWrappedAndDefaults(t *testing.T) {
	resetErrorsMap(t)

	// Nil registrations are ignored safely.
	RegisterErrorHandler(nil, func(err any) any { return "bad" })
	RegisterErrorHandler(reflect.TypeOf(customErr{}), nil)

	RegisterErrorHandler(reflect.TypeOf(customErr{}), func(err any) any {
		return map[string]string{"custom": err.(customErr).msg}
	})

	// Exact type match.
	got := handleError(customErr{msg: "direct"})
	m, ok := got.(map[string]string)
	if !ok || m["custom"] != "direct" {
		t.Fatalf("exact match: got %#v", got)
	}

	// Wrapped error via fmt.Errorf("%w").
	wrapped := fmt.Errorf("outer: %w", customErr{msg: "inner"})
	got = handleError(wrapped)
	m, ok = got.(map[string]string)
	if !ok || m["custom"] != "inner" {
		t.Fatalf("wrapped match: got %#v", got)
	}

	// Multi-error via errors.Join.
	joined := errors.Join(errors.New("other"), customErr{msg: "joined"})
	got = handleError(joined)
	m, ok = got.(map[string]string)
	if !ok || m["custom"] != "joined" {
		t.Fatalf("joined match: got %#v", got)
	}

	// Default string and error handling.
	if e, ok := handleError("str-err").(def.Error); !ok || e.ErrorMessage != "str-err" {
		t.Fatalf("string error: got %#v", handleError("str-err"))
	}
	if e, ok := handleError(errors.New("std-err")).(def.Error); !ok || e.ErrorMessage != "std-err" {
		t.Fatalf("std error: got %#v", handleError(errors.New("std-err")))
	}

	// Unknown panic value keeps backwards-compatible empty string payload.
	if got := handleError(12345); got != "" {
		t.Fatalf("unknown type: want empty string, got %#v", got)
	}
}

func TestRegisterErrorHandlerConcurrent(t *testing.T) {
	resetErrorsMap(t)

	var wg sync.WaitGroup
	typ := reflect.TypeOf(customErr{})
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			RegisterErrorHandler(typ, func(err any) any {
				return err.(customErr).msg
			})
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_ = handleError(customErr{msg: "race"})
			}
		}()
	}
	wg.Wait()
}
