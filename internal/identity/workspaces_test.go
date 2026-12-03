package identity

import (
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/notifications"
)

func TestWorkspaceLifecycle(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	admin := f.account("admin@example.com", true)
	member := f.account("member@example.com", false)

	if _, err := f.id.CreateOwnedWorkspace(ctx, member, "mine", nil); !errors.Is(err, ErrAdminRequired) {
		t.Fatalf("member create: %v", err)
	}
	alpha, err := f.id.CreateOwnedWorkspace(ctx, admin, "alpha", nil)
	if err != nil || alpha.Role != RoleOwner || alpha.State != WorkspaceActive {
		t.Fatalf("create %+v %v", alpha, err)
	}
	if _, err := f.id.CreateOwnedWorkspace(ctx, admin, "alpha", nil); !errors.Is(err, ErrExists) {
		t.Fatalf("duplicate: %v", err)
	}
	if _, err := f.id.DeleteWorkspace(ctx, admin, "alpha"); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("delete last: %v", err)
	}
	if _, err := f.id.CreateOwnedWorkspace(ctx, admin, "beta", nil); err != nil {
		t.Fatal(err)
	}
	dbtest.Exec(t, f.pool, `insert into workspace_members (workspace_id, user_id, role) select w.id, u.id, 'member'
		from workspaces w, users u where w.name = 'alpha' and u.email = 'member@example.com'`)

	renamed, err := f.id.RenameWorkspace(ctx, member, "alpha", "gamma")
	if err != nil || renamed.Name != "gamma" || renamed.Role != RoleMember {
		t.Fatalf("rename %+v %v", renamed, err)
	}
	if _, err := f.id.RenameWorkspace(ctx, member, "gamma", "beta"); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("rename onto taken name: %v", err)
	}
	if _, err := f.id.RenameWorkspace(ctx, member, "beta", "delta"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("rename non-member: %v", err)
	}

	mine, err := f.id.Workspaces(ctx, member)
	if err != nil || len(mine) != 1 || mine[0].Name != "gamma" {
		t.Fatalf("member list %+v %v", mine, err)
	}

	restricted := f.tokenPrincipal("member@example.com", "gamma")
	if _, err := f.id.DeleteWorkspace(ctx, member, "gamma"); !errors.Is(err, ErrAdminRequired) {
		t.Fatalf("member delete: %v", err)
	}
	if _, err := f.id.Invite(ctx, admin, "gamma", "guest@example.com", RoleMember); err != nil {
		t.Fatal(err)
	}
	deleting, err := f.id.DeleteWorkspace(ctx, admin, "gamma")
	if err != nil || deleting.State != WorkspaceDeleting {
		t.Fatalf("delete %+v %v", deleting, err)
	}
	if _, err := f.id.AuthorizeWorkspace(ctx, member, "gamma"); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("authorize deleting: %v", err)
	}
	var revoked bool
	if err := f.pool.QueryRow(ctx, "select revoked_at is not null from api_tokens where id = $1", uuid.UUID(*restricted.Token)).Scan(&revoked); err != nil || !revoked {
		t.Fatalf("restricted token revoked=%v %v", revoked, err)
	}
	var invitations int
	var state string
	if err := f.pool.QueryRow(ctx, `select (select count(*) from invitations), (select state from email_outbox)`).Scan(&invitations, &state); err != nil {
		t.Fatal(err)
	}
	if invitations != 0 || state != string(notifications.StateDiscarded) {
		t.Fatalf("invitations %d, email %s", invitations, state)
	}
	shown, err := f.id.GetWorkspace(ctx, member, "gamma")
	if err != nil || shown.State != WorkspaceDeleting {
		t.Fatalf("get deleting %+v %v", shown, err)
	}
	if again, err := f.id.DeleteWorkspace(ctx, admin, "gamma"); err != nil || again.State != WorkspaceDeleting {
		t.Fatalf("resume %+v %v", again, err)
	}
	listed, _ := f.id.DeletingWorkspaces(ctx, 10)
	if len(listed) != 1 || listed[0].Name != "gamma" {
		t.Fatalf("deleting list %+v", listed)
	}
	if removed, err := f.id.FinishWorkspaceDeletion(ctx, listed[0].ID); err != nil || !removed {
		t.Fatalf("finish deleting workspace: removed=%v %v", removed, err)
	}
	if _, err := f.id.GetWorkspace(ctx, admin, "gamma"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("finished deletion: %v", err)
	}
	betaWS, _ := f.id.GetWorkspace(ctx, admin, "beta")
	if removed, err := f.id.FinishWorkspaceDeletion(ctx, betaWS.ID); err != nil || removed {
		t.Fatalf("finish active workspace: removed=%v %v", removed, err)
	}
	if _, err := f.id.GetWorkspace(ctx, admin, "beta"); err != nil {
		t.Fatalf("active workspace removed: %v", err)
	}
}

func TestConcurrentDeletionKeepsOneWorkspace(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	admin := f.account("admin@example.com", true)
	for _, name := range []string{"one", "two"} {
		if _, err := f.id.CreateOwnedWorkspace(ctx, admin, name, nil); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, name := range []string{"one", "two"} {
		wg.Go(func() { _, errs[i] = f.id.DeleteWorkspace(ctx, admin, name) })
	}
	wg.Wait()
	if (errs[0] == nil) == (errs[1] == nil) || (apitypes.CodeOf(errs[0]) != apitypes.Conflict && apitypes.CodeOf(errs[1]) != apitypes.Conflict) {
		t.Fatalf("results %v", errs)
	}
}

func TestMembers(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	owner := f.account("owner@example.com", false)
	adminMember := f.account("helper@example.com", false)
	plain := f.account("plain@example.com", false)
	outsider := f.account("outsider@example.com", false)
	platform := f.account("platform@example.com", true)
	ws, err := f.id.CreateWorkspace(ctx, "acme", "owner@example.com")
	if err != nil {
		t.Fatal(err)
	}
	dbtest.Exec(t, f.pool, `insert into workspace_members (workspace_id, user_id, role)
		select $1, id, case email when 'helper@example.com' then 'administrator' else 'member' end
		from users where email in ('helper@example.com', 'plain@example.com')`, uuid.UUID(ws.ID))

	members, err := f.id.ListMembers(ctx, plain, "acme")
	if err != nil || len(members) != 3 || members[0].Role != RoleOwner || members[0].Email != "owner@example.com" {
		t.Fatalf("members %+v %v", members, err)
	}
	if _, err := f.id.ListMembers(ctx, outsider, "acme"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("outsider list: %v", err)
	}

	if _, err := f.id.SetMemberRole(ctx, plain, "acme", adminMember.User, RoleMember); apitypes.CodeOf(err) != apitypes.Forbidden {
		t.Fatalf("member changes role: %v", err)
	}
	if _, err := f.id.SetMemberRole(ctx, adminMember, "acme", owner.User, RoleMember); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("demote owner: %v", err)
	}
	if _, err := f.id.SetMemberRole(ctx, adminMember, "acme", plain.User, RoleOwner); apitypes.CodeOf(err) != apitypes.InvalidRequest {
		t.Fatalf("grant owner: %v", err)
	}
	promoted, err := f.id.SetMemberRole(ctx, adminMember, "acme", plain.User, RoleAdministrator)
	if err != nil || promoted.Role != RoleAdministrator || promoted.Email != "plain@example.com" {
		t.Fatalf("promote %+v %v", promoted, err)
	}
	if _, err := f.id.SetMemberRole(ctx, adminMember, "acme", outsider.User, RoleMember); !errors.Is(err, ErrNotFound) {
		t.Fatalf("role of non-member: %v", err)
	}
	if _, err := f.id.SetMemberRole(ctx, platform, "acme", plain.User, RoleMember); err != nil {
		t.Fatalf("platform admin: %v", err)
	}

	if err := f.id.RemoveMember(ctx, plain, "acme", adminMember.User); apitypes.CodeOf(err) != apitypes.Forbidden {
		t.Fatalf("member removes other: %v", err)
	}
	if err := f.id.RemoveMember(ctx, owner, "acme", owner.User); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("owner leaves: %v", err)
	}
	if err := f.id.RemoveMember(ctx, adminMember, "acme", owner.User); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("remove owner: %v", err)
	}
	if err := f.id.RemoveMember(ctx, plain, "acme", plain.User); err != nil {
		t.Fatalf("leave: %v", err)
	}
	if _, err := f.id.AuthorizeWorkspace(ctx, plain, "acme"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("after leaving: %v", err)
	}
	if err := f.id.RemoveMember(ctx, owner, "acme", adminMember.User); err != nil {
		t.Fatalf("remove: %v", err)
	}
	members, _ = f.id.ListMembers(ctx, owner, "acme")
	if len(members) != 1 {
		t.Fatalf("members left %+v", members)
	}
}

func TestInvitations(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	owner := f.signIn(gitHubAccount{ID: 1, Login: "owner", Name: "Olive Owner", Email: "owner@example.com", Verified: true})
	workspaces, _ := f.id.Workspaces(ctx, owner)
	ws := workspaces[0].Name
	plain := f.account("plain@example.com", false)
	guest := f.account("someone-else@example.com", false)
	dbtest.Exec(t, f.pool, `insert into workspace_members (workspace_id, user_id, role)
		select w.id, u.id, 'member' from workspaces w, users u where w.name = $1 and u.email = 'plain@example.com'`, ws)

	if _, err := f.id.Invite(ctx, plain, ws, "new@example.com", RoleMember); apitypes.CodeOf(err) != apitypes.Forbidden {
		t.Fatalf("member invites: %v", err)
	}
	for _, bad := range []string{"no-at", "a@b", "two@@example.com", "sp ace@example.com"} {
		if _, err := f.id.Invite(ctx, owner, ws, bad, RoleMember); apitypes.CodeOf(err) != apitypes.InvalidRequest {
			t.Fatalf("bad email %q: %v", bad, err)
		}
	}
	if _, err := f.id.Invite(ctx, owner, ws, "PLAIN@example.com", RoleMember); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("invite member: %v", err)
	}
	inv, err := f.id.Invite(ctx, owner, ws, " Guest@Example.com ", RoleAdministrator)
	if err != nil || inv.Email != "guest@example.com" || inv.InvitedByName != "Olive Owner" || inv.Delivery != notifications.StateQueued {
		t.Fatalf("invite %+v %v", inv, err)
	}
	if _, err := f.id.Invite(ctx, owner, ws, "guest@example.com", RoleMember); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("second invite: %v", err)
	}

	token := f.invitationToken(inv.ID)
	preview, err := f.id.PreviewInvitation(ctx, token)
	if err != nil || preview.WorkspaceName != ws || preview.Role != RoleAdministrator || preview.Expired {
		t.Fatalf("preview %+v %v", preview, err)
	}

	resent, err := f.id.ResendInvitation(ctx, owner, ws, inv.ID)
	if err != nil || resent.InvitedByName != "Olive Owner" {
		t.Fatalf("resend %+v %v", resent, err)
	}
	if _, err := f.id.PreviewInvitation(ctx, token); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old link: %v", err)
	}
	var discarded, queued int
	if err := f.pool.QueryRow(ctx, `select count(*) filter (where state = 'discarded'), count(*) filter (where state = 'queued') from email_outbox`).Scan(&discarded, &queued); err != nil || discarded != 1 || queued != 1 {
		t.Fatalf("outbox discarded=%d queued=%d %v", discarded, queued, err)
	}
	token = f.invitationToken(inv.ID)

	listed, err := f.id.ListInvitations(ctx, owner, ws)
	if err != nil || len(listed) != 1 || listed[0].Delivery != notifications.StateQueued {
		t.Fatalf("list %+v %v", listed, err)
	}
	if _, err := f.id.ListInvitations(ctx, plain, ws); apitypes.CodeOf(err) != apitypes.Forbidden {
		t.Fatalf("member lists invitations: %v", err)
	}
	other := f.signIn(gitHubAccount{ID: 2, Login: "other", Email: "other@example.com", Verified: true})
	otherWS, _ := f.id.Workspaces(ctx, other)
	if err := f.id.RevokeInvitation(ctx, other, otherWS[0].Name, inv.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoke from other workspace: %v", err)
	}

	joined, member, err := f.id.AcceptInvitation(ctx, guest, token)
	if err != nil || joined.Name != ws || joined.CreatedAt.IsZero() || member.Role != RoleAdministrator || member.Email != "someone-else@example.com" {
		t.Fatalf("accept %+v %+v %v", joined, member, err)
	}
	if _, _, err := f.id.AcceptInvitation(ctx, guest, token); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second accept: %v", err)
	}
	if _, err := f.id.AuthorizeWorkspaceRole(ctx, guest, ws, RoleAdministrator); err != nil {
		t.Fatalf("joined administrator: %v", err)
	}

	up, _ := f.id.Invite(ctx, owner, ws, "elsewhere@example.com", RoleAdministrator)
	_, raised, err := f.id.AcceptInvitation(ctx, plain, f.invitationToken(up.ID))
	if err != nil || raised.Role != RoleAdministrator {
		t.Fatalf("raise %+v %v", raised, err)
	}
	down, _ := f.id.Invite(ctx, owner, ws, "down@example.com", RoleMember)
	_, kept, err := f.id.AcceptInvitation(ctx, plain, f.invitationToken(down.ID))
	if err != nil || kept.Role != RoleAdministrator {
		t.Fatalf("keep %+v %v", kept, err)
	}

	late, _ := f.id.Invite(ctx, owner, ws, "late@example.com", RoleMember)
	lateToken := f.invitationToken(late.ID)
	dbtest.Exec(t, f.pool, "update invitations set expires_at = now() - interval '1 second' where id = $1", uuid.UUID(late.ID))
	if p, err := f.id.PreviewInvitation(ctx, lateToken); err != nil || !p.Expired {
		t.Fatalf("expired preview %+v %v", p, err)
	}
	if _, _, err := f.id.AcceptInvitation(ctx, guest, lateToken); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("accept expired: %v", err)
	}
	if err := f.id.DeclineInvitation(ctx, lateToken); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("decline expired: %v", err)
	}
	if _, err := f.id.ResendInvitation(ctx, owner, ws, late.ID); err != nil {
		t.Fatal(err)
	}
	lateToken = f.invitationToken(late.ID)
	if err := f.id.DeclineInvitation(ctx, lateToken); err != nil {
		t.Fatalf("decline: %v", err)
	}

	revokable, _ := f.id.Invite(ctx, owner, ws, "revoke@example.com", RoleMember)
	if err := f.id.RevokeInvitation(ctx, owner, ws, revokable.ID); err != nil {
		t.Fatal(err)
	}
	if left, _ := f.id.ListInvitations(ctx, owner, ws); len(left) != 0 {
		t.Fatalf("open invitations %+v", left)
	}
}

func TestConcurrentAcceptIsSingleUse(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	owner := f.account("owner@example.com", false)
	if _, err := f.id.CreateWorkspace(ctx, "acme", "owner@example.com"); err != nil {
		t.Fatal(err)
	}
	inv, err := f.id.Invite(ctx, owner, "acme", "guest@example.com", RoleMember)
	if err != nil {
		t.Fatal(err)
	}
	token := f.invitationToken(inv.ID)
	const n = 5
	people := make([]Principal, n)
	for i := range n {
		people[i] = f.account(string(rune('a'+i))+"@example.com", false)
	}
	var wg sync.WaitGroup
	joined := make([]bool, n)
	for i := range n {
		wg.Go(func() {
			_, _, err := f.id.AcceptInvitation(ctx, people[i], token)
			joined[i] = err == nil
			if err != nil && !errors.Is(err, ErrNotFound) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	count := 0
	for _, ok := range joined {
		if ok {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("%d accepts succeeded", count)
	}
}

func TestAnswerRacingDeletionDoesNotDeadlock(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	admin := f.account("admin@example.com", true)
	guest := f.account("guest@example.com", false)
	if _, err := f.id.CreateOwnedWorkspace(ctx, admin, "keep", nil); err != nil {
		t.Fatal(err)
	}
	for n := range 20 {
		name := "race-" + string(rune('a'+n))
		if _, err := f.id.CreateOwnedWorkspace(ctx, admin, name, nil); err != nil {
			t.Fatal(err)
		}
		inv, err := f.id.Invite(ctx, admin, name, "guest@example.com", RoleMember)
		if err != nil {
			t.Fatal(err)
		}
		token := f.invitationToken(inv.ID)
		var wg sync.WaitGroup
		var deleteErr, answerErr error
		wg.Go(func() { _, deleteErr = f.id.DeleteWorkspace(ctx, admin, name) })
		wg.Go(func() {
			if n%2 == 0 {
				_, _, answerErr = f.id.AcceptInvitation(ctx, guest, token)
			} else {
				answerErr = f.id.DeclineInvitation(ctx, token)
			}
		})
		wg.Wait()
		var pgErr *pgconn.PgError
		for _, err := range []error{deleteErr, answerErr} {
			if errors.As(err, &pgErr) {
				t.Fatalf("round %d: %v", n, err)
			}
		}
		if deleteErr != nil || (answerErr != nil && !errors.Is(answerErr, ErrNotFound)) {
			t.Fatalf("round %d: delete %v, answer %v", n, deleteErr, answerErr)
		}
	}
}

func (f *fixture) invitationToken(id InvitationID) string {
	f.t.Helper()
	var body string
	err := f.pool.QueryRow(f.t.Context(), `select o.body_text from invitations i join email_outbox o on o.id = i.message_id where i.id = $1`, uuid.UUID(id)).Scan(&body)
	if err != nil {
		f.t.Fatal(err)
	}
	prefix := publicURL + "/invitations/"
	start := strings.Index(body, prefix)
	if start < 0 {
		f.t.Fatalf("no link in %q", body)
	}
	return strings.TrimPrefix(strings.Fields(body[start:])[0], prefix)
}
