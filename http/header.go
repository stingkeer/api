package http

import (
	"net/http"

	"go.aew.app/api.v1/def"
)

var _ def.ReadHeader = (*readHead)(nil)

type readHead struct {
	req *http.Request
}

func (r *readHead) Get(key string) string {
	if r == nil || r.req == nil {
		return ""
	}
	return r.req.Header.Get(key)
}

func (r *readHead) Values(key string) []string {
	if r == nil || r.req == nil {
		return nil
	}
	return r.req.Header.Values(key)
}
