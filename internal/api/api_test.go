package api

import (
	"context"
	"testing"

	"github.com/roehrijn/dev-inbox/internal/model"
)

func TestListAllFailures(t *testing.T) {
	next := &model.PRKey{Owner: "o", Repo: "r", Number: 1}
	for name, resp := range map[string]ListResponse{
		"error reply":          {Error: "boom"},
		"empty page, not last": {Next: next},
	} {
		calls := 0
		_, err := ListAll(context.Background(), func(context.Context, ListRequest) (ListResponse, error) {
			if calls++; calls > 1 {
				t.Fatalf("%s: requested %d pages", name, calls)
			}
			return resp, nil
		})
		if err == nil {
			t.Errorf("%s: ListAll succeeded, want an error", name)
		}
	}
}

func TestEventSubject(t *testing.T) {
	ev := model.Event{Type: model.EventMerged, PR: model.PRKey{Owner: "Acme-CO", Repo: "foo.github.io", Number: 7}}
	if got, want := EventSubject(ev), "devinbox.events.pr.acme-co.foo%2Egithub%2Eio.7.merged"; got != want {
		t.Fatalf("EventSubject = %q, want %q", got, want)
	}
}
