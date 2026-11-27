package ws

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
)

// Envelope is the default JSON message envelope decoded by Router:
//
//	{"type": "chat", "data": {"text": "hello"}}
type Envelope struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

// EnvelopeDecoder extracts an event name and raw payload bytes from a Message.
type EnvelopeDecoder func(msg Message) (event string, payload []byte, err error)

// RouterOption customizes a Router.
type RouterOption func(*Router)

// WithEnvelopeDecoder overrides how Router extracts event names and payloads.
func WithEnvelopeDecoder(fn EnvelopeDecoder) RouterOption {
	return func(r *Router) { r.decoder = fn }
}

// WithUnknownHandler handles messages whose event type has no registered handler.
func WithUnknownHandler(fn func(c *Conn, event string, payload []byte) error) RouterOption {
	return func(r *Router) { r.onUnknown = fn }
}

// WithRouterErrorHandler intercepts decode or handler errors inside Router.Serve.
// If set, Router.Serve reports errors to this callback instead of closing the
// connection, keeping the receive loop running for subsequent messages.
func WithRouterErrorHandler(fn func(c *Conn, event string, err error)) RouterOption {
	return func(r *Router) { r.onError = fn }
}

// Router dispatches inbound WebSocket messages to typed event handlers.
type Router struct {
	mu        sync.RWMutex
	handlers  map[string]func(c *Conn, payload []byte) error
	decoder   EnvelopeDecoder
	onUnknown func(c *Conn, event string, payload []byte) error
	onError   func(c *Conn, event string, err error)
}

// NewRouter creates a new typed event router.
// By default it decodes JSON Envelope frames: {"type": "...", "data": ...}.
func NewRouter(opts ...RouterOption) *Router {
	r := &Router{
		handlers: make(map[string]func(c *Conn, payload []byte) error),
		decoder:  defaultEnvelopeDecoder,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}
	return r
}

func defaultEnvelopeDecoder(msg Message) (string, []byte, error) {
	var env Envelope
	if err := json.Unmarshal(msg.Data, &env); err != nil {
		return "", nil, fmt.Errorf("websocket router decode envelope: %w", err)
	}
	if env.Type == "" {
		return "", nil, errors.New("websocket router: missing envelope type")
	}
	return env.Type, env.Data, nil
}

// On registers a typed JSON handler for event on r.
// Empty or null payloads leave T at its zero value without failing unmarshal.
func On[T any](r *Router, event string, handler func(c *Conn, payload T) error) {
	if r == nil || handler == nil {
		return
	}
	OnRaw(r, event, func(c *Conn, payload []byte) error {
		var v T
		trimmed := bytes.TrimSpace(payload)
		if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
			if err := json.Unmarshal(trimmed, &v); err != nil {
				return fmt.Errorf("websocket router decode %q: %w", event, err)
			}
		}
		return handler(c, v)
	})
}

// OnRaw registers a raw-payload handler for event on r.
func OnRaw(r *Router, event string, handler func(c *Conn, payload []byte) error) {
	if r == nil || handler == nil {
		return
	}
	r.mu.Lock()
	r.handlers[event] = handler
	r.mu.Unlock()
}

// Dispatch decodes and routes a single Message to its registered handler.
func (r *Router) Dispatch(c *Conn, msg Message) error {
	event, payload, err := r.decoder(msg)
	if err != nil {
		return err
	}
	r.mu.RLock()
	h, ok := r.handlers[event]
	unknown := r.onUnknown
	r.mu.RUnlock()

	if !ok {
		if unknown != nil {
			return unknown(c, event, payload)
		}
		return fmt.Errorf("websocket router: unknown event %q", event)
	}
	return h(c, payload)
}

// Serve runs a blocking receive loop on c, dispatching every inbound message
// through r. The connection is closed when Serve exits.
func (r *Router) Serve(c *Conn) {
	c.ReceiveMessage(func(msg Message) error {
		event, payload, err := r.decoder(msg)
		if err != nil {
			if r.onError != nil {
				r.onError(c, "", err)
				return nil
			}
			return err
		}
		r.mu.RLock()
		h, ok := r.handlers[event]
		unknown := r.onUnknown
		onErr := r.onError
		r.mu.RUnlock()

		var callErr error
		if !ok {
			if unknown != nil {
				callErr = unknown(c, event, payload)
			} else {
				callErr = fmt.Errorf("websocket router: unknown event %q", event)
			}
		} else {
			callErr = h(c, payload)
		}
		if callErr != nil && onErr != nil {
			onErr(c, event, callErr)
			return nil
		}
		return callErr
	})
}
