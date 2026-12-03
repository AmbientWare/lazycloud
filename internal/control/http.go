package control

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

func checkKind(spec apitypes.WorkloadSpec) error {
	http, pod := spec.Http, spec.Pod
	var ok bool
	switch spec.Kind {
	case apitypes.WorkloadKindFunction:
		ok = http == nil && pod == nil
	case apitypes.WorkloadKindEndpoint:
		ok = pod == nil && http != nil && http.Kind == apitypes.HttpKindEndpoint
	case apitypes.WorkloadKindAsgi:
		ok = pod == nil && http != nil && (http.Kind == apitypes.HttpKindAsgi || http.Kind == apitypes.HttpKindRealtime)
	case apitypes.WorkloadKindPod:
		ok = http == nil && pod != nil && pod.Kind != apitypes.PodKindSandbox
	case apitypes.WorkloadKindSandbox:
		ok = http == nil && pod != nil && pod.Kind == apitypes.PodKindSandbox
	}
	if !ok {
		return invalidSpec(spec.Name, fmt.Sprintf("kind %q does not match its http and pod sections", spec.Kind))
	}
	return nil
}

const (
	httpTimeoutSeconds  = 180
	httpKeepWarmSeconds = 180
	defaultRoute        = "/"
	hostnameRouteKey    = "http_routes_hostname_key"
)

var defaultMethods = []apitypes.HttpMethod{apitypes.HttpMethodGET, apitypes.HttpMethodPOST} //nolint:gochecknoglobals // a constant list

func resolveHTTP(spec apitypes.WorkloadSpec, out *apitypes.WorkloadSpec) error {
	out.Authorized = new(pick.Or(spec.Authorized, true))
	if spec.Http == nil {
		return nil
	}
	h := *spec.Http
	if !h.Kind.Valid() {
		return invalidSpec(spec.Name, fmt.Sprintf("unknown http kind %q", h.Kind))
	}
	if spec.TimeoutSeconds == nil {
		out.TimeoutSeconds = new(httpTimeoutSeconds)
	}
	switch {
	case spec.Cron != nil:
		return invalidSpec(spec.Name, "schedules apply to functions, not HTTP workloads")
	case spec.InProcess != nil && *spec.InProcess:
		return invalidSpec(spec.Name, "in_process applies to functions; HTTP workers admit concurrent requests themselves")
	}
	if spec.KeepWarmSeconds == nil && !keepsWarmFloor(*out) {
		out.KeepWarmSeconds = new(httpKeepWarmSeconds)
	}
	h.Workers = new(pick.Or(h.Workers, 1))
	if h.Kind == apitypes.HttpKindEndpoint {
		h.Route = new(pick.Or(h.Route, defaultRoute))
		methods := slices.Clone(defaultMethods)
		if h.Methods != nil {
			methods = nil
			for _, m := range *h.Methods {
				if !slices.Contains(methods, m) {
					methods = append(methods, m)
				}
			}
		}
		h.Methods = &methods
	} else if setsEndpointRouting(h) {
		return invalidSpec(spec.Name, "route and methods apply to endpoints; an ASGI app answers every path")
	} else {
		h.Route, h.Methods = nil, nil
	}
	out.Http = &h
	return nil
}

func setsEndpointRouting(h apitypes.HttpSpec) bool {
	return (h.Methods != nil && !slices.Equal(*h.Methods, defaultMethods)) || (h.Route != nil && *h.Route != defaultRoute)
}

// Deployment subdomains are DNS labels: a stem from the name, an 8-hex
// digest of the workload's identity, and room for the "-latest" or "-vN" a
// host may append.
const (
	maxLabelLength = 63
	digestLength   = 8
	maxStemLength  = maxLabelLength - 1 - digestLength - len("-latest")
)

// Subdomain is the DNS label every version of a workload answers on. It is a
// digest of the workspace, app, name and kind, so it survives redeploys and
// an app recreated under the same name keeps its URL. The digest is hex, so
// it is never mistaken for the "-vN" that may follow it.
func Subdomain(workspace uuid.UUID, app, name string, kind apitypes.WorkloadKind) string {
	var stem strings.Builder
	dash := false
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		if ('a' <= r && r <= 'z') || ('0' <= r && r <= '9') {
			if dash && stem.Len() > 0 {
				stem.WriteByte('-')
			}
			dash = false
			stem.WriteRune(r)
			continue
		}
		dash = true
	}
	label := stem.String()
	if len(label) > maxStemLength {
		label = strings.TrimRight(label[:maxStemLength], "-")
	}
	digest := workloadIdentityDigest(workspace, app, name, kind)
	if label == "" {
		return digest
	}
	return label + "-" + digest
}

func workloadIdentityDigest(workspace uuid.UUID, app, name string, kind apitypes.WorkloadKind) string {
	identity := strings.Join([]string{workspace.String(), app, name, string(kind)}, "\x00")
	sum := sha256.Sum256([]byte(identity))
	return hex.EncodeToString(sum[:])[:digestLength]
}

func claimWorkloadRoute(ctx context.Context, tx pgx.Tx, q *Queries, workspace, workload uuid.UUID, app string, spec apitypes.WorkloadSpec) error {
	var hostname *string
	if spec.Http != nil && spec.Http.Domain != nil {
		if err := billing.AdmitCustomDomain(ctx, tx, workspace); err != nil {
			return fmt.Errorf("function %s: %w", spec.Name, err)
		}
		registered, err := q.OwnerRegisteredDomain(ctx, OwnerRegisteredDomainParams{WorkspaceID: workspace, Hostname: *spec.Http.Domain})
		if err != nil {
			return fmt.Errorf("read domain registration: %w", err)
		}
		if !registered {
			return invalidSpec(spec.Name, *spec.Http.Domain+" is not registered to this account; register it with `lazycloud domain add` first")
		}
		hostname = spec.Http.Domain
	}
	subdomain := Subdomain(workspace, app, spec.Name, spec.Kind)
	if err := q.FreeDeletedRoutes(ctx, FreeDeletedRoutesParams{Subdomain: subdomain, Hostname: hostname}); err != nil {
		return fmt.Errorf("free deleted routes: %w", err)
	}
	err := q.ClaimRoute(ctx, ClaimRouteParams{WorkloadID: workload, Subdomain: subdomain, Hostname: hostname})
	if database.IsUniqueViolation(err) {
		reason := "its subdomain collides with another deployment; rename it"
		if pgErr := (*pgconn.PgError)(nil); errors.As(err, &pgErr) && pgErr.ConstraintName == hostnameRouteKey {
			reason = *hostname + " already serves another deployment"
		}
		return &apitypes.Error{Code: apitypes.Conflict, Message: fmt.Sprintf("function %s: %s", spec.Name, reason)}
	}
	if err != nil {
		return fmt.Errorf("claim route: %w", err)
	}
	return nil
}
