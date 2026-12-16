package billing

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
)

// Request is work a workspace wants to take on.
type Request struct {
	Workspace uuid.UUID
	// Start is how many containers the caller creates now in its
	// transaction; Admit grants up to that many under the account's
	// concurrency limit.
	Start int
	// Cold marks work with no container to run on: Admit refuses it when
	// the account already runs the most containers its plan allows.
	Cold bool
	// GPUs is the cards each container holds; 0 is a CPU container. Such
	// containers count against the GPU pool by their cards instead of the
	// CPU pool.
	GPUs int
	// GPUModels are the models the work accepts, in preference order; empty
	// or GPUAny accepts any model the account may use.
	GPUModels []GPUType
	// Pinned marks placement in a chosen region or zone, which needs a plan
	// with region selection.
	Pinned bool
	// Machine marks work pinned to a joined machine. It, and work in a
	// connected account's workspace, may run GPU models the platform fleet
	// does not offer.
	Machine bool
	// Database marks a managed database's container, which starts while the
	// platform is stopped.
	Database bool
}

// GPUAny accepts whichever model has capacity.
const GPUAny GPUType = "any"

// Grant is what Admit allows.
type Grant struct {
	// Start is how many of the requested containers may start.
	Start int
	// GPUModels are the models placement may give a GPU container: the
	// requested ones the account may use, every allowed model for any. On
	// the platform fleet only the models it offers are among them.
	GPUModels []GPUType
}

// standing is an account's billing state as admission reads it.
type standing struct {
	user           uuid.UUID
	plan           Plan
	status         string
	hasCard        bool
	complimentary  bool
	limit          *int64
	balance        int64
	monthSpent     int64
	changePending  bool
	entitlements   Entitlements
	stricterLimits Entitlements
}

// readStanding returns the account of user, creating it on first use.
func readStanding(ctx context.Context, q *Queries, user uuid.UUID) (standing, error) {
	if err := ensureAccount(ctx, q, user); err != nil {
		return standing{}, err
	}
	row, err := q.AccountStanding(ctx, user)
	if err != nil {
		return standing{}, fmt.Errorf("read billing account: %w", err)
	}
	plan, err := planOfTerms(TermsVersion(row.TermsVersion))
	if err != nil {
		return standing{}, err
	}
	s := standing{
		user: user, plan: plan, status: row.Status, hasCard: row.PaymentMethodAttachedAt != nil,
		complimentary: row.ComplimentarySince != nil, limit: row.MonthlyUsageLimitNanos,
		balance: row.BalanceNanos - row.AccruedNanos, changePending: row.PlanChangePending,
		monthSpent: spentThisMonth(row.Now, row.MonthStartedAt, row.MonthSpentNanos, row.AccruedNanos),
	}
	s.entitlements, err = accountEntitlements(plan, s.hasCard, s.complimentary)
	if err != nil {
		return standing{}, err
	}
	s.stricterLimits = s.entitlements
	if row.ScheduledTermsVersion != nil && !s.complimentary {
		next, err := planOfTerms(TermsVersion(*row.ScheduledTermsVersion))
		if err != nil {
			return standing{}, err
		}
		s.stricterLimits.MaxWorkspaces = stricter(s.stricterLimits.MaxWorkspaces, next.Entitlements.MaxWorkspaces)
		s.stricterLimits.MaxMembers = min(s.stricterLimits.MaxMembers, next.Entitlements.MaxMembers)
		s.stricterLimits.ExtraMembers = s.stricterLimits.ExtraMembers && next.Entitlements.ExtraMembers
	}
	return s, nil
}

func stricter(a, b Limit) Limit {
	switch {
	case a.Unlimited:
		return b
	case b.Unlimited:
		return a
	}
	return Limit{Max: min(a.Max, b.Max)}
}

// fundsRefusal is why the account may not start billed work, or nil.
func (s standing) fundsRefusal() error {
	switch {
	case s.complimentary:
		return nil
	case s.status == statusPastDue:
		return &apitypes.Error{Code: apitypes.PaymentRequired, Message: "a payment for this account did not go through; update the card on file to start new work"}
	case s.balance <= 0:
		return &apitypes.Error{Code: apitypes.PaymentRequired, Message: "add credit before starting more billed work"}
	case s.limit != nil && s.monthSpent >= *s.limit:
		return &apitypes.Error{Code: apitypes.PaymentRequired, Message: "the monthly usage limit has been reached"}
	}
	return nil
}

const statusPastDue = "past_due"

// Admit decides, inside the caller's transaction, whether the workspace's
// billing account may take on req. It refuses GPU work only the platform
// fleet can serve, naming only models it does not offer, as Unsupported;
// work for a stopped platform fleet as Unavailable;
// work the account cannot pay for as PaymentRequired; and cold work at the
// concurrency limit as LimitReached. Starting containers takes the
// account's container lock for the rest of tx, so concurrent starts count
// each other.
func Admit(ctx context.Context, tx pgx.Tx, req Request) (Grant, error) {
	q := New(tx)
	ws, err := q.AdmissionWorkspace(ctx, req.Workspace)
	if err != nil {
		return Grant{}, fmt.Errorf("read workspace owner: %w", err)
	}
	owner, fleet := ws.UserID, !req.Machine && !ws.Connected
	if fleet && ws.FleetStopped && !req.Database {
		return Grant{}, refuseStopped()
	}
	if req.GPUs > 0 && fleet {
		if err := unoffered(req.GPUModels); err != nil {
			return Grant{}, err
		}
	}
	if req.Start > 0 {
		if err := q.LockAccountPlanLimitedAdditions(ctx, owner); err != nil {
			return Grant{}, fmt.Errorf("lock account plan-limited additions: %w", err)
		}
	}
	s, err := readStanding(ctx, q, owner)
	if err != nil {
		return Grant{}, err
	}
	if err := s.fundsRefusal(); err != nil {
		return Grant{}, err
	}
	if req.Pinned && !s.entitlements.RegionSelection {
		return Grant{}, &apitypes.Error{Code: apitypes.PaymentRequired, Message: s.regionRefusal().sentence()}
	}
	var grant Grant
	if req.GPUs > 0 {
		models, refused := s.entitlements.gpuModels(req.GPUModels, fleet)
		if refused != nil {
			return Grant{}, &apitypes.Error{Code: apitypes.PaymentRequired, Message: s.gpuModelRefusal(*refused).sentence()}
		}
		grant.GPUModels = models
	}
	if req.Start == 0 && !req.Cold {
		return grant, nil
	}
	live, err := q.OwnerLiveContainers(ctx, owner)
	if err != nil {
		return Grant{}, fmt.Errorf("count live containers: %w", err)
	}
	if req.GPUs > 0 {
		limit := s.entitlements.MaxGPUs
		if req.Cold && int(live.Gpus)+req.GPUs > limit {
			return Grant{}, &apitypes.Error{Code: apitypes.LimitReached, Message: fmt.Sprintf(
				"this account already holds %d GPUs across the containers it is running or has queued, and %d more would pass the most its plan allows (%d)",
				live.Gpus, req.GPUs, limit)}
		}
		grant.Start = max(0, min(req.Start, (limit-int(live.Gpus))/req.GPUs))
		return grant, nil
	}
	limit := s.entitlements.MaxCPUContainers
	if req.Cold && int(live.CpuContainers) >= limit {
		return Grant{}, &apitypes.Error{Code: apitypes.LimitReached, Message: fmt.Sprintf(
			"this account already has %d containers running or queued, which is the most its plan allows (%d)", live.CpuContainers, limit)}
	}
	grant.Start = max(0, min(req.Start, limit-int(live.CpuContainers)))
	return grant, nil
}

// AdmitPlatformWork refuses the platform's own work, which no account pays
// for, while the platform is stopped.
func AdmitPlatformWork(ctx context.Context, tx pgx.Tx) error {
	stopped, err := New(tx).FleetStopped(ctx)
	if err != nil {
		return fmt.Errorf("read whether the platform is stopped: %w", err)
	}
	if stopped {
		return refuseStopped()
	}
	return nil
}

func refuseStopped() error {
	return &apitypes.Error{Code: apitypes.Unavailable, Message: "LazyCloud is paused and starts no new work; try again later"}
}

// unoffered refuses a GPU preference that names models and none the fleet
// offers. Any, or no model by name, takes whatever the fleet offers.
func unoffered(requested []GPUType) error {
	var models []GPUType
	for _, m := range requested {
		if m == GPUAny || GPUEnabled(string(m)) {
			return nil
		}
		models = append(models, m)
	}
	if len(models) > 0 {
		return gpuUnavailable(models)
	}
	return nil
}

// gpuModels narrows requested models to the ones the account may use, and
// on the platform fleet to the ones it offers. A request for any model, or
// for none by name, gets every model left; the first named model the
// account may not use refuses the request.
func (e Entitlements) gpuModels(requested []GPUType, fleet bool) ([]GPUType, *GPUType) {
	allowed := e.GPUTypes
	if fleet {
		allowed = slices.DeleteFunc(slices.Clone(allowed), func(m GPUType) bool { return !GPUEnabled(string(m)) })
	}
	var named []GPUType
	for _, m := range requested {
		if m == GPUAny {
			return allowed, nil
		}
		if fleet && !GPUEnabled(string(m)) {
			continue
		}
		if !slices.Contains(e.GPUTypes, m) {
			return nil, &m
		}
		named = append(named, m)
	}
	if len(named) == 0 {
		return allowed, nil
	}
	return named, nil
}

func joinModels(models []GPUType) string {
	return strings.Join(gpuNames(models), ", ")
}

// planChangePending refuses plan-limited additions while a change is
// settling, because the limit they would be held to is about to change.
func planChangePending() error {
	return &apitypes.Error{Code: apitypes.Conflict, Message: "this account cannot add plan-limited resources while a plan change is pending"}
}

// AdmitWorkspace applies the owner's workspace limit to a new workspace,
// inside the creating transaction. An account's first workspace is always
// allowed. Concurrent additions count each other.
func AdmitWorkspace(ctx context.Context, tx pgx.Tx, owner uuid.UUID) error {
	q := New(tx)
	if err := q.LockAccountPlanLimitedAdditions(ctx, owner); err != nil {
		return fmt.Errorf("lock account plan-limited additions: %w", err)
	}
	owned, err := q.OwnedWorkspaceCount(ctx, owner)
	if err != nil {
		return fmt.Errorf("count owned workspaces: %w", err)
	}
	if owned == 0 {
		return nil
	}
	s, err := readStanding(ctx, q, owner)
	if err != nil {
		return err
	}
	if s.changePending {
		return planChangePending()
	}
	if l := s.stricterLimits.MaxWorkspaces; !l.Unlimited && int(owned) >= l.Max {
		return &apitypes.Error{Code: apitypes.LimitReached, Message: fmt.Sprintf(
			"this account already owns %d workspaces, which is the most its plan allows (%d)", owned, l.Max)}
	}
	return nil
}

// Candidate is who would join a workspace: an invited email, or the
// signed-in user accepting.
type Candidate struct {
	Email string
	User  *uuid.UUID
}

// AdmitMember applies the workspace owner's member limit, counted in
// distinct people across every workspace the owner holds, the owner
// included. An invitation holds a seat while it is open, so sending one
// counts open offers; accepting one counts members. Someone already in
// another of the owner's workspaces takes no new seat. Past the number the
// plan includes, a plan that sells seats admits anyone the account can pay
// for and any other plan refuses. Concurrent invitations and acceptances
// count each other.
func AdmitMember(ctx context.Context, tx pgx.Tx, workspace uuid.UUID, who Candidate) error {
	q := New(tx)
	owner, err := q.WorkspaceOwner(ctx, workspace)
	if err != nil {
		return fmt.Errorf("read workspace owner: %w", err)
	}
	if err := q.LockAccountPlanLimitedAdditions(ctx, owner); err != nil {
		return fmt.Errorf("lock account plan-limited additions: %w", err)
	}
	s, err := readStanding(ctx, q, owner)
	if err != nil {
		return err
	}
	if s.changePending {
		return planChangePending()
	}
	var seated bool
	if who.User != nil {
		seated, err = q.OwnerHasMember(ctx, OwnerHasMemberParams{OwnerID: owner, MemberID: *who.User})
	} else {
		seated, err = q.OwnerHasMemberEmail(ctx, OwnerHasMemberEmailParams{OwnerID: owner, Email: strings.ToLower(who.Email)})
	}
	if err != nil {
		return fmt.Errorf("check membership: %w", err)
	}
	if seated {
		return nil
	}
	members, err := q.OwnerMemberCount(ctx, owner)
	if err != nil {
		return fmt.Errorf("count members: %w", err)
	}
	var offers int32
	if who.User == nil {
		if offers, err = q.OwnerOpenInvitations(ctx, owner); err != nil {
			return fmt.Errorf("count open invitations: %w", err)
		}
	}
	included := s.stricterLimits.MaxMembers
	if int(members+offers) < included {
		return nil
	}
	held := ""
	if offers > 0 {
		held = fmt.Sprintf(" and %d open invitations", offers)
	}
	if !s.stricterLimits.ExtraMembers {
		return &apitypes.Error{Code: apitypes.LimitReached, Message: fmt.Sprintf(
			"this account already has %d members%s, which is the most its plan allows (%d)", members, held, included)}
	}
	unpaid := s.fundsRefusal()
	if unpaid == nil {
		return nil
	}
	return &apitypes.Error{Code: apitypes.PaymentRequired, Message: fmt.Sprintf(
		"this account already has %d members%s, which is all its plan includes (%d), and each one more is a paid seat: %s",
		members, held, included, unpaid)}
}

// AdmitDisk applies the plan's disk allowance inside the transaction that
// creates or grows a disk. declaredBytes is what the workspace's live disks
// would declare in total; its database volumes count beside them. Free
// allows none. The account must be able to pay for the disk.
func AdmitDisk(ctx context.Context, tx pgx.Tx, workspace uuid.UUID, declaredBytes int64) error {
	q := New(tx)
	s, err := workspaceStanding(ctx, q, workspace)
	if err != nil {
		return err
	}
	if err := s.fundsRefusal(); err != nil {
		return err
	}
	held, err := q.WorkspaceDeclaredStorage(ctx, WorkspaceDeclaredStorageParams{WorkspaceID: workspace})
	if err != nil {
		return fmt.Errorf("read declared storage: %w", err)
	}
	if r := s.diskRefusal(declaredBytes + held.VolumeBytes); r != nil {
		return &apitypes.Error{Code: apitypes.LimitReached, Message: r.sentence()}
	}
	return nil
}

// AdmitStorage refuses new stored bytes, a volume, a volume upload or an
// artifact, to a workspace whose owner cannot pay for them. Reads and
// deletes stay open so the owner can take data out.
func AdmitStorage(ctx context.Context, db DBTX, workspace uuid.UUID) error {
	s, err := workspaceStanding(ctx, New(db), workspace)
	if err != nil {
		return err
	}
	return s.fundsRefusal()
}

// DatabaseRequest is a managed database a workspace wants to create, resize,
// grow or start.
type DatabaseRequest struct {
	Workspace uuid.UUID
	Database  *uuid.UUID
	VolumeGiB *int64
}

// AdmitDatabase decides, inside the caller's transaction, whether the
// workspace may take on req. It refuses one the owner cannot pay for as
// PaymentRequired, a new one while the platform is stopped as
// Unavailable, and a volume that would take the workspace's disks and
// database volumes past the plan's disk allowance as LimitReached. Its
// container is held to the account's concurrency when execution starts it.
func AdmitDatabase(ctx context.Context, tx pgx.Tx, req DatabaseRequest) error {
	q := New(tx)
	ws, err := q.AdmissionWorkspace(ctx, req.Workspace)
	if err != nil {
		return fmt.Errorf("read workspace owner: %w", err)
	}
	if req.Database == nil && ws.FleetStopped && !ws.Connected {
		return refuseStopped()
	}
	s, err := readStanding(ctx, q, ws.UserID)
	if err != nil {
		return err
	}
	if err := s.fundsRefusal(); err != nil {
		return err
	}
	if req.VolumeGiB == nil {
		return nil
	}
	held, err := q.WorkspaceDeclaredStorage(ctx, WorkspaceDeclaredStorageParams{WorkspaceID: req.Workspace, ExceptDatabase: req.Database})
	if err != nil {
		return fmt.Errorf("read declared storage: %w", err)
	}
	if r := s.diskRefusal(held.DiskBytes + held.VolumeBytes + *req.VolumeGiB*bytesPerGiB); r != nil {
		return &apitypes.Error{Code: apitypes.LimitReached, Message: r.sentence()}
	}
	return nil
}

func workspaceStanding(ctx context.Context, q *Queries, workspace uuid.UUID) (standing, error) {
	owner, err := q.WorkspaceOwner(ctx, workspace)
	if err != nil {
		return standing{}, fmt.Errorf("read workspace owner: %w", err)
	}
	return readStanding(ctx, q, owner)
}

// AdmitCustomDomain refuses a custom domain to a workspace whose owner's
// plan has none; Team and Business include them.
func AdmitCustomDomain(ctx context.Context, tx pgx.Tx, workspace uuid.UUID) error {
	owner, err := New(tx).WorkspaceOwner(ctx, workspace)
	if err != nil {
		return fmt.Errorf("read workspace owner: %w", err)
	}
	return AdmitAccountCustomDomain(ctx, tx, owner)
}

// AdmitAccountCustomDomain refuses registering a custom domain to an
// account whose plan has none; registrations belong to accounts.
func AdmitAccountCustomDomain(ctx context.Context, tx pgx.Tx, user uuid.UUID) error {
	return admitCapability(ctx, New(tx), user, func(e Entitlements) bool { return e.CustomDomains }, "custom domains require the Team plan")
}

// AdmitConnectedCloud refuses connecting a cloud account to an account whose
// plan does not include it; Business does.
func AdmitConnectedCloud(ctx context.Context, tx pgx.Tx, user uuid.UUID) error {
	return admitCapability(ctx, New(tx), user, func(e Entitlements) bool { return e.ConnectedCloud }, "connected cloud accounts require the Business plan")
}

func admitCapability(ctx context.Context, q *Queries, user uuid.UUID, has func(Entitlements) bool, refusal string) error {
	s, err := readStanding(ctx, q, user)
	if err != nil {
		return err
	}
	if s.changePending {
		return planChangePending()
	}
	if !has(s.entitlements) {
		return &apitypes.Error{Code: apitypes.PaymentRequired, Message: refusal}
	}
	return nil
}

// Retention is how long logs and artifacts of the workspace are kept, from
// its owner's plan.
func Retention(ctx context.Context, db DBTX, workspace uuid.UUID) (time.Duration, error) {
	e, err := workspaceEntitlements(ctx, db, workspace)
	if err != nil {
		return 0, err
	}
	return time.Duration(e.RetentionDays) * 24 * time.Hour, nil
}

// Retentions groups every workspace by how long its logs and request
// records are kept, each from its owner's plan as Retention reads one, in
// one statement. A workspace with no owner has no plan and is in no group.
func Retentions(ctx context.Context, db DBTX) (map[time.Duration][]uuid.UUID, error) {
	rows, err := New(db).WorkspaceTerms(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("read workspace terms: %w", err)
	}
	kept := map[time.Duration][]uuid.UUID{}
	for _, row := range rows {
		e, err := termsEntitlements(row)
		if err != nil {
			return nil, err
		}
		retention := time.Duration(e.RetentionDays) * 24 * time.Hour
		kept[retention] = append(kept[retention], row.WorkspaceID)
	}
	return kept, nil
}

func DatabaseBackups(ctx context.Context, db DBTX, workspace uuid.UUID) (int, error) {
	e, err := workspaceEntitlements(ctx, db, workspace)
	if err != nil {
		return 0, err
	}
	return e.DatabaseBackups, nil
}

func workspaceEntitlements(ctx context.Context, db DBTX, workspace uuid.UUID) (Entitlements, error) {
	rows, err := New(db).WorkspaceTerms(ctx, &workspace)
	if err != nil {
		return Entitlements{}, fmt.Errorf("read workspace terms: %w", err)
	}
	if len(rows) == 0 {
		return Entitlements{}, fmt.Errorf("workspace %s has no owner", workspace)
	}
	return termsEntitlements(rows[0])
}

func termsEntitlements(row WorkspaceTermsRow) (Entitlements, error) {
	terms := TermsFree
	if row.TermsVersion != nil {
		terms = TermsVersion(*row.TermsVersion)
	}
	plan, err := planOfTerms(terms)
	if err != nil {
		return Entitlements{}, err
	}
	return accountEntitlements(plan, row.HasCard, row.Complimentary)
}
