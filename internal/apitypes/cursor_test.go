package apitypes_test

import (
	"errors"
	"testing"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
)

func TestCursorsThisServerDidNotIssueAreRefused(t *testing.T) {
	t.Parallel()
	type position struct {
		App  string `json:"a"`
		Name string `json:"n"`
	}
	var got position
	if err := apitypes.DecodeCursor(apitypes.EncodeCursor(position{"shop", "web"}), &got); err != nil || got != (position{"shop", "web"}) {
		t.Fatalf("round trip %+v %v", got, err)
	}
	for _, foreign := range []string{"shop/web/function", "6f0c2b7e-3f4a-4c1d-9b8e-2a5d7c9e1f30", "12", "acme", "c2hvcA", "%%%"} {
		var p position
		if err := apitypes.DecodeCursor(foreign, &p); !errors.Is(err, apitypes.ErrInvalidCursor) {
			t.Errorf("cursor %q: %v %+v, want ErrInvalidCursor", foreign, err, p)
		}
	}
}
