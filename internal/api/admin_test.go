package api_test

import (
	"testing"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
)

func TestAccountAdministrationOverHTTP(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	admin := e.token("admin@example.com", true)
	restricted, err := e.identity.CreateToken(ctx, "admin@example.com", "acme", "test")
	if err != nil {
		t.Fatal(err)
	}

	var outsiderMe apitypes.Me
	if status := e.do("GET", "/v1/me", e.outsider, nil, &outsiderMe); status != 200 {
		t.Fatalf("outsider me: %d", status)
	}
	target := "/v1/users/" + outsiderMe.User.Id.String()
	var apiErr apitypes.Error
	for _, op := range []struct {
		method, path string
		body         any
	}{
		{"PATCH", target, map[string]string{"role": "administrator"}},
		{"GET", "/v1/billing/accounts", nil},
		{"PUT", "/v1/billing/accounts/" + outsiderMe.User.Id.String() + "/complimentary", apitypes.ComplimentaryRequest{Complimentary: true}},
		{"GET", "/v1/fleet", nil},
		{"GET", "/v1/fleet/nodes", nil},
	} {
		for name, token := range map[string]string{"member": e.owner, "restricted admin token": restricted} {
			if status := e.do(op.method, op.path, token, op.body, &apiErr); status != 403 || apiErr.Code != apitypes.Forbidden {
				t.Errorf("%s %s as a %s: %d %+v, want 403", op.method, op.path, name, status, apiErr)
			}
		}
	}
	if status := e.do("PATCH", target, admin, map[string]string{"role": "owner"}, &apiErr); status != 400 {
		t.Fatalf("unknown role: %d %+v", status, apiErr)
	}
	for name, token := range map[string]string{"member": e.owner, "admin": admin} {
		if status := e.do("PATCH", target, token, map[string]int{"x": 1}, &apiErr); status != 400 {
			t.Fatalf("%s sends an unknown field: %d %+v", name, status, apiErr)
		}
	}
	var user apitypes.User
	if status := e.do("PATCH", target, admin, map[string]string{"status": "disabled"}, &user); status != 200 || user.Status != apitypes.UserStatusDisabled {
		t.Fatalf("disable: %d %+v", status, user)
	}
	if status := e.do("GET", "/v1/me", e.outsider, nil, &apiErr); status != 401 {
		t.Fatalf("disabled account's token: %d", status)
	}
}

func TestAnAccountCreatesAndDeletesItsOwnWorkspaceOverHTTP(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	restricted, err := e.identity.CreateToken(t.Context(), "owner@example.com", "acme", "restricted")
	if err != nil {
		t.Fatal(err)
	}
	create := apitypes.WorkspaceRequest{Name: "more"}
	var apiErr apitypes.Error
	if status := e.do("POST", "/v1/workspaces", restricted, create, &apiErr); status != 403 || apiErr.Code != apitypes.Forbidden {
		t.Fatalf("a workspace token creates: %d %+v", status, apiErr)
	}
	var ws apitypes.Workspace
	if status := e.do("POST", "/v1/workspaces", e.owner, create, &ws); status != 201 || ws.Role == nil || *ws.Role != apitypes.WorkspaceRoleOwner {
		t.Fatalf("an account creates: %d %+v", status, ws)
	}
	for name, token := range map[string]string{"another account": e.outsider, "a workspace token": restricted} {
		if status := e.do("DELETE", "/v1/workspaces/more", token, nil, &apiErr); status != 403 || apiErr.Code != apitypes.Forbidden {
			t.Errorf("%s deletes: %d %+v", name, status, apiErr)
		}
	}
	if status := e.do("DELETE", "/v1/workspaces/more", e.owner, nil, &ws); status != 202 || ws.State != apitypes.WorkspaceStateDeleting {
		t.Fatalf("its owner deletes: %d %+v", status, ws)
	}
}
