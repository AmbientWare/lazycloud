package identity

import (
	"errors"
	"testing"
)

func TestWorkspaceAuthorization(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	id := f.id
	f.account("owner@example.com", false)
	f.account("other@example.com", false)
	f.account("admin@example.com", true)
	if _, err := id.CreateWorkspace(ctx, "alpha", "owner@example.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := id.CreateWorkspace(ctx, "beta", "owner@example.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := id.CreateWorkspace(ctx, "alpha", "other@example.com"); !errors.Is(err, ErrExists) {
		t.Fatalf("duplicate workspace: got %v, want ErrExists", err)
	}

	owner := f.tokenPrincipal("owner@example.com", "")
	restricted := f.tokenPrincipal("owner@example.com", "alpha")
	other := f.tokenPrincipal("other@example.com", "")
	admin := f.tokenPrincipal("admin@example.com", "")
	adminRestricted := f.tokenPrincipal("admin@example.com", "alpha")

	cases := []struct {
		name      string
		p         Principal
		workspace string
		want      error
	}{
		{"member", owner, "alpha", nil},
		{"restricted token in its workspace", restricted, "alpha", nil},
		{"restricted token elsewhere", restricted, "beta", ErrForbidden},
		{"non-member", other, "alpha", ErrForbidden},
		{"non-member, missing workspace", other, "gamma", ErrForbidden},
		{"admin without membership", admin, "beta", nil},
		{"admin, missing workspace", admin, "gamma", ErrNotFound},
		{"restricted admin token elsewhere", adminRestricted, "beta", ErrForbidden},
	}
	for _, c := range cases {
		ws, err := id.AuthorizeWorkspaceRole(ctx, c.p, c.workspace, RoleMember)
		if !errors.Is(err, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, err, c.want)
			continue
		}
		if err == nil && ws.Name != c.workspace {
			t.Errorf("%s: got workspace %q", c.name, ws.Name)
		}
	}

	listed, err := id.Workspaces(ctx, restricted)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].Name != "alpha" {
		t.Fatalf("restricted token lists %v, want only alpha", listed)
	}

	if _, err := id.Authenticate(ctx, "lc_unknown"); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("unknown token: got %v, want ErrUnauthenticated", err)
	}
}
