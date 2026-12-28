package edge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/database"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

// Provider terminates TLS for customer hostnames. The edge decides when a
// hostname should exist; the provider reports whether it serves.
type Provider interface {
	CreateHostname(ctx context.Context, hostname string) (ProviderHostname, error)
	// GetHostname reports (ProviderHostname{}, false, nil) when the provider
	// no longer holds the hostname.
	GetHostname(ctx context.Context, id string) (ProviderHostname, bool, error)
	// DeleteHostname succeeds when the provider already forgot it.
	DeleteHostname(ctx context.Context, id string) error
}

// ProviderHostname is what a provider reports about one hostname.
type ProviderHostname struct {
	ID    string
	Phase apitypes.DomainPhase
	// Records are what the provider still waits for beyond the routing
	// CNAME.
	Records      []apitypes.DnsRecord
	ErrorCode    *apitypes.DomainErrorCode
	ErrorMessage *string
}

var (
	// ErrDomainsUnavailable means no provider is configured.
	ErrDomainsUnavailable error = &apitypes.Error{Code: apitypes.Unavailable, Message: "custom domains are not available here"}
	// ErrDomainNotFound means the caller has no domain of that hostname.
	ErrDomainNotFound error = &apitypes.Error{Code: apitypes.NotFound, Message: "domain not found"}
)

var exactHostname = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)+$`)

const recheckInterval = 5 * time.Minute

func normalizeHostname(value string) (string, error) {
	hostname := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(value)), ".")
	if len(hostname) > 253 || !exactHostname.MatchString(hostname) {
		return "", apitypes.Invalid("domain must be an exact hostname such as app.acme.com")
	}
	return hostname, nil
}

func (e *Edge) provider(ctx context.Context) (Provider, error) {
	if e.domains == nil {
		e.logger.WarnContext(ctx, "custom domains need LAZYCLOUD_CLOUDFLARE_API_TOKEN and LAZYCLOUD_CLOUDFLARE_ZONE_ID")
		return nil, ErrDomainsUnavailable
	}
	return e.domains, nil
}

// CreateDomain lets the user's workspaces serve from a hostname. One the user
// already has is returned as it is.
func (e *Edge) CreateDomain(ctx context.Context, user identity.UserID, value string) (apitypes.Domain, error) {
	hostname, err := normalizeHostname(value)
	if err != nil {
		return apitypes.Domain{}, err
	}
	if base := e.urls.Base(); hostname == base || strings.HasSuffix(hostname, "."+base) {
		return apitypes.Domain{}, apitypes.Invalid("%s is this platform's own domain; every workload already has a hostname under it", base)
	}
	existing, err := e.queries.DomainByHostname(ctx, DomainByHostnameParams{UserID: uuid.UUID(user), Hostname: hostname})
	if err == nil {
		return e.domainOut(existing)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return apitypes.Domain{}, fmt.Errorf("read domain: %w", err)
	}
	provider, err := e.provider(ctx)
	if err != nil {
		return apitypes.Domain{}, err
	}
	if err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		return billing.AdmitAccountCustomDomain(ctx, tx, uuid.UUID(user))
	}); err != nil {
		return apitypes.Domain{}, fmt.Errorf("admit the domain: %w", err)
	}
	state, err := provider.CreateHostname(ctx, hostname)
	if err != nil {
		return apitypes.Domain{}, err
	}
	records, err := json.Marshal(pick.NonNil(state.Records))
	if err != nil {
		return apitypes.Domain{}, fmt.Errorf("encode records: %w", err)
	}
	row, err := e.queries.InsertDomain(ctx, InsertDomainParams{
		UserID: uuid.UUID(user), Hostname: hostname, Phase: string(state.Phase), ProviderHostnameID: &state.ID,
		RequiredRecords: records, ErrorCode: (*string)(state.ErrorCode), ErrorMessage: state.ErrorMessage,
	})
	if database.IsUniqueViolation(err) {
		if derr := provider.DeleteHostname(context.WithoutCancel(ctx), state.ID); derr != nil {
			e.logger.WarnContext(ctx, "delete provider hostname after a conflict", "hostname", hostname, "error", derr)
		}
		return apitypes.Domain{}, &apitypes.Error{Code: apitypes.Conflict, Message: hostname + " belongs to another account"}
	}
	if err != nil {
		return apitypes.Domain{}, fmt.Errorf("insert domain: %w", err)
	}
	return e.domainOut(row)
}

// ListDomains lists the user's registrations by hostname, re-reading those
// the provider is still working on.
func (e *Edge) ListDomains(ctx context.Context, user identity.UserID, after string, limit int) ([]apitypes.Domain, string, error) {
	size := database.PageSize[int32](limit)
	rows, err := e.queries.ListDomains(ctx, ListDomainsParams{UserID: uuid.UUID(user), After: after, MaxRows: size + 1})
	if err != nil {
		return nil, "", fmt.Errorf("list domains: %w", err)
	}
	next := ""
	rows, more := database.Page(rows, size)
	if more {
		next = rows[len(rows)-1].Hostname
	}
	out := make([]apitypes.Domain, len(rows))
	for n, row := range rows {
		if out[n], err = e.domainOut(e.refreshed(ctx, row)); err != nil {
			return nil, "", err
		}
	}
	return out, next, nil
}

// GetDomain returns one registration, re-read from the provider while it is
// unsettled. An unreachable provider leaves the last state.
func (e *Edge) GetDomain(ctx context.Context, user identity.UserID, hostname string) (apitypes.Domain, error) {
	row, err := e.domain(ctx, user, hostname)
	if err != nil {
		return apitypes.Domain{}, err
	}
	return e.domainOut(e.refreshed(ctx, row))
}

func (e *Edge) domain(ctx context.Context, user identity.UserID, hostname string) (CustomDomain, error) {
	row, err := e.queries.DomainByHostname(ctx, DomainByHostnameParams{UserID: uuid.UUID(user), Hostname: strings.ToLower(strings.TrimSpace(hostname))})
	if errors.Is(err, pgx.ErrNoRows) {
		return CustomDomain{}, ErrDomainNotFound
	}
	if err != nil {
		return CustomDomain{}, fmt.Errorf("read domain: %w", err)
	}
	return row, nil
}

// DeleteDomain deletes a domain and its certificate, refusing while a
// workload in any workspace the user owns still serves it.
func (e *Edge) DeleteDomain(ctx context.Context, user identity.UserID, hostname string) error {
	row, err := e.domain(ctx, user, hostname)
	if err != nil {
		return err
	}
	serving, err := e.queries.DomainServes(ctx, DomainServesParams{UserID: uuid.UUID(user), Hostname: &row.Hostname})
	if err != nil {
		return fmt.Errorf("read deployments serving the domain: %w", err)
	}
	if len(serving) > 0 {
		var names []string
		hidden := 0
		for _, s := range serving {
			if s.Visible {
				names = append(names, s.AppName+":"+s.Name)
			} else {
				hidden++
			}
		}
		if hidden > 0 {
			names = append(names, fmt.Sprintf("%d workload(s) in workspaces you do not own", hidden))
		}
		return &apitypes.Error{Code: apitypes.Conflict, Message: fmt.Sprintf("%s still serves %s; remove the domain from those workloads first", row.Hostname, strings.Join(names, ", "))}
	}
	if row.ProviderHostnameID != nil {
		provider, err := e.provider(ctx)
		if err != nil {
			return err
		}
		if err := provider.DeleteHostname(ctx, *row.ProviderHostnameID); err != nil {
			return err
		}
	}
	if err := e.queries.DeleteDomain(ctx, row.ID); err != nil {
		return fmt.Errorf("delete domain: %w", err)
	}
	return nil
}

// ReconcileDomains re-reads registrations the provider has been working on
// for longer than recheckInterval, so a domain becomes ready, and routable,
// without anyone asking. It returns how many it re-read.
func (e *Edge) ReconcileDomains(ctx context.Context) (int, error) {
	if e.domains == nil {
		return 0, nil
	}
	rows, err := e.queries.UnsettledDomains(ctx, UnsettledDomainsParams{Before: new(time.Now().Add(-recheckInterval)), MaxRows: 50})
	if err != nil {
		return 0, fmt.Errorf("list unsettled domains: %w", err)
	}
	for _, row := range rows {
		e.refreshed(ctx, row)
	}
	return len(rows), nil
}

func (e *Edge) reconcileDomains(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		if _, err := e.ReconcileDomains(ctx); err != nil && ctx.Err() == nil {
			e.logger.WarnContext(ctx, "reconcile custom domains", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (e *Edge) refreshed(ctx context.Context, row CustomDomain) CustomDomain {
	phase := apitypes.DomainPhase(row.Phase)
	if e.domains == nil || (phase != apitypes.DomainPhaseAwaitingVerification && phase != apitypes.DomainPhaseValidating) {
		return row
	}
	state := ProviderHostname{Phase: apitypes.DomainPhaseActionRequired}
	if row.ProviderHostnameID != nil {
		got, found, err := e.domains.GetHostname(ctx, *row.ProviderHostnameID)
		if err != nil {
			e.logger.WarnContext(ctx, "custom domain refresh failed; returning the last state", "hostname", row.Hostname, "error", err)
			return row
		}
		state = got
		if !found {
			code := apitypes.DomainErrorCodeHostnameRejected
			message := "the certificate provider no longer has this domain; delete it here and create it again"
			state = ProviderHostname{Phase: apitypes.DomainPhaseActionRequired, ErrorCode: &code, ErrorMessage: &message}
		}
	}
	records := state.Records
	if records == nil && state.Phase == phase {
		_ = json.Unmarshal(row.RequiredRecords, &records)
	}
	encoded, err := json.Marshal(pick.NonNil(records))
	if err != nil {
		return row
	}
	updated, err := e.queries.SettleDomain(ctx, SettleDomainParams{
		ID: row.ID, Phase: string(state.Phase), RequiredRecords: encoded,
		ErrorCode: (*string)(state.ErrorCode), ErrorMessage: state.ErrorMessage,
	})
	if err != nil {
		e.logger.WarnContext(ctx, "record custom domain state", "hostname", row.Hostname, "error", err)
		return row
	}
	if apitypes.DomainPhase(updated.Phase) == apitypes.DomainPhaseReady {
		e.logger.InfoContext(ctx, "custom domain ready", "hostname", row.Hostname)
	}
	return updated
}

func (e *Edge) domainOut(row CustomDomain) (apitypes.Domain, error) {
	out := apitypes.Domain{
		Id: row.ID, Hostname: row.Hostname, Phase: apitypes.DomainPhase(row.Phase), CnameTarget: e.urls.Base(),
		RequiredRecords: []apitypes.DnsRecord{}, ErrorMessage: row.ErrorMessage,
		VerifiedAt: row.VerifiedAt, LastCheckedAt: row.LastCheckedAt, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
	if err := json.Unmarshal(row.RequiredRecords, &out.RequiredRecords); err != nil {
		return apitypes.Domain{}, fmt.Errorf("decode domain records: %w", err)
	}
	if row.ErrorCode != nil {
		code := apitypes.DomainErrorCode(*row.ErrorCode)
		out.ErrorCode = &code
	}
	return out, nil
}
