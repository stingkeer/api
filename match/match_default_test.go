package match

import (
	"fmt"
	"net/url"
	"sync"
	"testing"

	"go.aew.app/api.v1/def"
)

func TestMatchConcurrentPathParams(t *testing.T) {
	m := NewMatchImpl()
	m.Add("/users/<id>/posts/<post>", &def.Entry{
		Url:        "/users/<id>/posts/<post>",
		HttpMethod: "GET",
	})

	const workers = 32
	const iters = 200
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		w := w
		go func() {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				wantID := fmt.Sprintf("u%d", w)
				wantPost := fmt.Sprintf("p%d", i)
				u := &url.URL{Path: "/users/" + wantID + "/posts/" + wantPost}
				ent := m.Match(u)
				if ent == nil {
					t.Errorf("expected match for %s", u.Path)
					return
				}
				if got := ent.Ids.Get("id"); got != wantID {
					t.Errorf("id: want %q, got %q", wantID, got)
					return
				}
				if got := ent.Ids.Get("post"); got != wantPost {
					t.Errorf("post: want %q, got %q", wantPost, got)
					return
				}
			}
		}()
	}
	wg.Wait()
}
