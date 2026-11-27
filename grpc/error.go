package apigrpc

import (
	"encoding/json"
	"fmt"
	"net/http"
)

// HTTPError is returned by typed client helpers (Call, Get, Post, ...) when
// the remote HTTP API handler replies with a non-2xx HTTP status code.
type HTTPError struct {
	StatusCode  int
	Headers     http.Header
	ContentType string
	Body        []byte
}

func (e *HTTPError) Error() string {
	if len(e.Body) == 0 {
		return fmt.Sprintf("api grpc http error: status %d (%s)", e.StatusCode, http.StatusText(e.StatusCode))
	}
	snippet := string(e.Body)
	if len(snippet) > 512 {
		snippet = snippet[:512] + "..."
	}
	return fmt.Sprintf("api grpc http error: status %d: %s", e.StatusCode, snippet)
}

// String returns the raw response body as a string.
func (e *HTTPError) String() string {
	return string(e.Body)
}

// JSON unmarshals the error response body into out.
func (e *HTTPError) JSON(out any) error {
	return json.Unmarshal(e.Body, out)
}
