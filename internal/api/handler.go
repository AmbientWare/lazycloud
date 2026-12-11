package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/getkin/kin-openapi/routers/gorillamux"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/callbacks"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/control"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/databases"
	"github.com/AmbientWare/lazycloud/internal/edge"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/images"
	"github.com/AmbientWare/lazycloud/internal/notifications"
	"github.com/AmbientWare/lazycloud/internal/observability"
	"github.com/AmbientWare/lazycloud/internal/schedules"
	"github.com/AmbientWare/lazycloud/internal/secrets"
	"github.com/AmbientWare/lazycloud/internal/storage"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

const (
	base64InputBytes        = (execution.MaxPayloadBytes + 2) / 3 * 4
	largestInputsPerRequest = 3
	maxRequestBytes         = largestInputsPerRequest * base64InputBytes
	// maxPublicRequestBytes bounds the body of a request anyone may send.
	maxPublicRequestBytes = 1 << 20
	statusClientClosed    = 499
)

type Owners struct {
	Identity      *identity.Identity
	Control       *control.Control
	Storage       *storage.Storage
	Execution     *execution.Execution
	Images        *images.Images
	Notifications *notifications.Notifications
	Secrets       *secrets.Secrets
	Webhooks      *callbacks.Webhooks
	Schedules     *schedules.Schedules
	Billing       *billing.Billing
	Compute       *compute.Compute
	Databases     *databases.Databases
	Observability *observability.Observability
	Changes       *observability.Changes
	// Listener must listen on Channels.
	Listener *database.Listener
	Edge     *edge.Edge
	SSH      *execution.SSHKeys
}

type Config struct {
	// PublicURL is the dashboard origin. Cookie-authenticated requests that
	// change state must send it as their Origin, and device logins point
	// people at its /activate page.
	PublicURL string
	// ResendWebhookSecret verifies delivery reports; empty refuses them.
	ResendWebhookSecret string
	// ClientReleaseVersion, when set, is sent on every response so older
	// CLIs tell their users to run `lazycloud update`.
	ClientReleaseVersion string
	// AgentDistDir holds agent release archives for /install/agent.
	AgentDistDir string
}

// Channels are the notification channels Owners.Listener must listen on.
func Channels() []database.Channel {
	return []database.Channel{
		database.ChannelTask, database.ChannelTaskFinished, database.ChannelLogs, database.ChannelClaim, database.ChannelContainerOp,
		database.ChannelImageBuild, database.ChannelImageBuildLog, execution.ChannelContainerLog, storage.ChannelQueue,
		identity.ChannelAccess,
	}
}

const recommendedClientHeader = "X-Lazycloud-Recommended-Client-Version"

// NewHandler serves the public API, browser sign-in and provider webhooks.
// document is the parsed OpenAPI document from GetSpec; handlers only read
// it, so one parse may serve every handler of a process.
func NewHandler(document *openapi3.T, owners Owners, cfg Config, logger *slog.Logger) (http.Handler, error) {
	s, ops, err := newServer(document, owners, cfg, logger, signedIn)
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+signInStartPath, s.startSignIn)
	mux.HandleFunc("GET "+identity.SignInCallbackPath, s.completeSignIn)
	mux.HandleFunc("GET "+edge.AppSignInPath, s.signInToApp)
	mux.HandleFunc("POST /webhooks/resend", s.receiveResendWebhook)
	mux.HandleFunc("POST /webhooks/stripe", s.receiveStripeWebhook)
	s.installRoutes(mux)
	// net/http routes HEAD to a GET pattern.
	mux.HandleFunc("GET "+LinksPath+"{token}", s.openLink)
	mux.Handle("/", s.authenticate(ops))
	outer := http.NewServeMux()
	s.workloadRoutes(outer)
	outer.Handle("/", s.limitBody(mux))
	return s.recommendClient(outer), nil
}

// NewContainerHandler serves the same operations to container API requests.
// Their context carries the container principal from WithContainer; they
// have no bearer token or session.
func NewContainerHandler(document *openapi3.T, owners Owners, cfg Config, logger *slog.Logger) (http.Handler, error) {
	s, ops, err := newServer(document, owners, cfg, logger, fromContainer)
	if err != nil {
		return nil, err
	}
	return s.limitBody(s.requireContainer(ops)), nil
}

func newServer(document *openapi3.T, owners Owners, cfg Config, logger *slog.Logger, holds schemeHolder) (*server, http.Handler, error) {
	if err := owners.Listener.Require(Channels()...); err != nil {
		return nil, nil, fmt.Errorf("api owners: %w", err)
	}
	router, err := gorillamux.NewRouter(document)
	if err != nil {
		return nil, nil, fmt.Errorf("route the api document: %w", err)
	}
	s := &server{owners: owners, cfg: cfg, logger: logger}
	strict := NewStrictHandlerWithOptions(s, []StrictMiddlewareFunc{nameOperation, withQuery, withRequest}, StrictHTTPServerOptions{
		RequestErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
			s.writeError(w, r, fmt.Errorf("%w: %w", errInvalidRequest, err))
		},
		ResponseErrorHandlerFunc: s.writeError,
	})
	handler := HandlerWithOptions(strict, StdHTTPServerOptions{
		ErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
			s.writeError(w, r, fmt.Errorf("%w: %w", errInvalidRequest, err))
		},
	})
	return s, s.admitThenValidate(router, holds, handler), nil
}

// schemeHolder reports whether the caller in ctx holds the credential a
// security scheme of the document names.
type schemeHolder func(ctx context.Context, scheme string) bool

func (holds schemeHolder) meets(ctx context.Context) func(openapi3.SecurityRequirement) bool {
	return func(requirement openapi3.SecurityRequirement) bool {
		for scheme := range requirement {
			if !holds(ctx, scheme) {
				return false
			}
		}
		return true
	}
}

// admitThenValidate decides whether the caller may make the request before
// any of its body is read, so a caller who may not is never made to wait for
// or buffer one; then it checks the request against the document.
func (s *server) admitThenValidate(router routers.Router, holds schemeHolder, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		route, params, err := router.FindRoute(r)
		if err != nil {
			apitypes.WriteError(w, http.StatusNotFound, apitypes.NotFound, "no such operation")
			return
		}
		security := route.Spec.Security
		if route.Operation.Security != nil {
			security = *route.Operation.Security
		}
		switch {
		case len(security) == 0:
			r.Body = http.MaxBytesReader(w, r.Body, maxPublicRequestBytes)
		case !slices.ContainsFunc(security, holds.meets(r.Context())):
			s.writeError(w, r, identity.ErrUnauthenticated)
			return
		}
		ctx, err := s.authorizeWorkspace(r.Context(), route.Operation.OperationID, params)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		r = r.WithContext(ctx)
		// The validator reads the whole body before it checks security, so it
		// is given none to check.
		admitted := *route.Operation
		admitted.Security = &openapi3.SecurityRequirements{}
		validated := *route
		validated.Operation = &admitted
		err = openapi3filter.ValidateRequest(ctx, &openapi3filter.RequestValidationInput{
			Request: r, PathParams: params, QueryParams: r.URL.Query(), Route: &validated,
		})
		var (
			tooLarge *http.MaxBytesError
			invalid  *openapi3filter.RequestError
		)
		switch {
		case err == nil:
			next.ServeHTTP(w, r)
		case errors.As(err, &tooLarge):
			s.writeError(w, r, err)
		case errors.As(err, &invalid) && invalid.Reason == "reading failed":
			apitypes.WriteError(w, http.StatusBadRequest, apitypes.InvalidRequest, "the request body could not be read")
		case errors.As(err, &invalid):
			// kin-openapi puts the useful sentence on the first line.
			message, _, _ := strings.Cut(err.Error(), "\n")
			apitypes.WriteError(w, http.StatusBadRequest, apitypes.InvalidRequest, message)
		default:
			s.writeError(w, r, err)
		}
	})
}

func nameOperation(next StrictHandlerFunc, operationID string) StrictHandlerFunc {
	return func(ctx context.Context, w http.ResponseWriter, r *http.Request, request any) (any, error) {
		telemetry.SetRoute(ctx, operationID)
		return next(ctx, w, r, request)
	}
}

type principalKey struct{}

func principalFrom(ctx context.Context) (identity.Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(identity.Principal)
	return p, ok
}

type containerKey struct{}

// WithContainer marks ctx as a container API request from p.
func WithContainer(ctx context.Context, p identity.ContainerPrincipal) context.Context {
	return context.WithValue(ctx, containerKey{}, p)
}

func containerFrom(ctx context.Context) (identity.ContainerPrincipal, bool) {
	p, ok := ctx.Value(containerKey{}).(identity.ContainerPrincipal)
	return p, ok
}

func fromContainer(ctx context.Context, scheme string) bool {
	_, ok := containerFrom(ctx)
	return ok && scheme == "bearer"
}

func (s *server) requireContainer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := containerFrom(r.Context())
		if !ok {
			s.writeError(w, r, identity.ErrUnauthenticated)
			return
		}
		route, err := s.owners.Execution.Route(r.Context(), execution.ContainerID(p.Container))
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if !runsDeployedFunctionCode(route) {
			apitypes.WriteError(w, http.StatusForbidden, apitypes.Forbidden, "this container has no access to the platform API")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func runsDeployedFunctionCode(route execution.ContainerRoute) bool {
	return route.Purpose == execution.PurposeServe && route.Kind != apitypes.WorkloadKindPod && route.Kind != apitypes.WorkloadKindSandbox
}

func signedIn(ctx context.Context, scheme string) bool {
	p, ok := principalFrom(ctx)
	return ok && (scheme == "bearer" && p.Token != nil || scheme == "session" && p.Session != nil)
}

func (s *server) limitBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxRequestBytes)
		next.ServeHTTP(w, r)
	})
}

func (s *server) recommendClient(next http.Handler) http.Handler {
	if s.cfg.ClientReleaseVersion == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(recommendedClientHeader, s.cfg.ClientReleaseVersion)
		next.ServeHTTP(w, r)
	})
}

// Browsers attach the session cookie to requests other sites start, so a
// cookie-authenticated request that changes state must come from the
// dashboard's origin.
func (s *server) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header, session := r.Header.Get("Authorization"), sessionCookie(r)
		authenticate := func(ctx context.Context) (identity.Principal, error) { return s.sessionPrincipal(ctx, session) }
		if header != "" {
			scheme, token, ok := strings.Cut(header, " ")
			if !ok || !strings.EqualFold(scheme, "bearer") || token == "" {
				s.writeError(w, r, identity.ErrUnauthenticated)
				return
			}
			authenticate = func(ctx context.Context) (identity.Principal, error) {
				return s.owners.Identity.Authenticate(ctx, token)
			}
		}
		p, err := authenticate(r.Context())
		switch {
		case header == "" && errors.Is(err, identity.ErrUnauthenticated):
			next.ServeHTTP(w, r)
			return
		case err != nil:
			s.writeError(w, r, err)
			return
		case header == "" && !safeMethod(r.Method) && s.refuseCrossOrigin(w, r):
			return
		}
		ctx, end := context.WithCancelCause(r.Context())
		held := &standing{authenticate: authenticate, end: end}
		defer held.release()
		ctx = context.WithValue(context.WithValue(ctx, principalKey{}, p), standingKey{}, held)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

const (
	// accessRecheck bounds how long a request outlives access that ended
	// with no notification: a credential that expired, or a change committed
	// while the listener was not connected or between the request's
	// authorization and its subscription.
	accessRecheck = time.Minute
	// accessRetry is how soon a check that could not be made is made again.
	// It doubles with each failure in a row, up to accessRecheck.
	accessRetry = time.Second
)

// standing ends a request when the access that admitted it ends. A stream
// is served long after the check that admitted it.
type standing struct {
	authenticate func(context.Context) (identity.Principal, error)
	end          context.CancelCauseFunc
	watching     sync.WaitGroup
}

type standingKey struct{}

func (h *standing) release() {
	h.end(nil)
	h.watching.Wait()
}

// admit authorizes a request in the workspace named, and for a viewer in
// these apps of it. While the request is served, each change to the caller's
// or the workspace's access has it authenticate its credential and authorize
// again in the workspace it was admitted to, whatever that is now named, and
// a refusal ends the request's context. A check that could not be made ends
// nothing: what is already open needs no database, and is checked again
// soon. A container request stands on its container's assignment instead.
func (s *server) admit(ctx context.Context, name string, required identity.Role, apps ...string) (identity.Workspace, error) {
	within := func(ws identity.Workspace, err error) (identity.Workspace, error) {
		for _, app := range apps {
			if err == nil {
				err = ws.Apps.Require(app)
			}
		}
		return ws, err
	}
	ws, err := within(s.workspace(ctx, name, required))
	held, ok := ctx.Value(standingKey{}).(*standing)
	if err != nil || !ok {
		return ws, err
	}
	p, _ := principalFrom(ctx)
	notified, unsubscribe := s.owners.Listener.Notified(identity.ChannelAccess, p.User.String(), ws.ID.String())
	held.watching.Go(func() {
		defer unsubscribe()
		wait, retry := accessRecheck, accessRetry
		timer := time.NewTimer(wait)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-notified:
			case <-timer.C:
			}
			p, err := held.authenticate(ctx)
			if err == nil {
				_, err = within(s.owners.Identity.ReauthorizeWorkspace(ctx, p, ws.ID, required))
			}
			var refusal *apitypes.Error
			switch {
			case err == nil:
				wait, retry = accessRecheck, accessRetry
			case errors.As(err, &refusal):
				held.end(err)
				return
			default:
				if retry == accessRetry && ctx.Err() == nil {
					s.logger.WarnContext(ctx, "access could not be checked; the request stays open", "workspace", ws.ID, "error", err)
				}
				wait, retry = retry, min(2*retry, accessRecheck)
			}
			timer.Reset(wait)
		}
	})
	return ws, nil
}

func (s *server) refuseCrossOrigin(w http.ResponseWriter, r *http.Request) bool {
	if s.cfg.PublicURL != "" && r.Header.Get("Origin") == s.cfg.PublicURL {
		return false
	}
	apitypes.WriteError(w, http.StatusForbidden, apitypes.Forbidden, "a browser request must come from the dashboard")
	return true
}

func safeMethod(method string) bool {
	return method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions
}

var errInvalidRequest = errors.New("invalid request")

func (s *server) writeError(w http.ResponseWriter, r *http.Request, err error) {
	if ended := context.Cause(r.Context()); ended != nil && !errors.Is(ended, context.Canceled) {
		err = ended
	}
	var (
		refused        *control.RefusedError
		owner          *apitypes.Error
		tooLarge       *http.MaxBytesError
		unconvertible  *images.ConversionError
		secretMissing  *secrets.NotFoundError
		unsupported    *execution.UnsupportedError
		signInProvider *identity.WorkOSError
	)
	switch {
	case errors.As(err, &refused):
		writeRefused(w, refused)
	case errors.Is(err, observability.ErrTooManyStreams):
		apitypes.WriteError(w, http.StatusTooManyRequests, apitypes.Unavailable, err.Error())
	case errors.As(err, &owner):
		apitypes.WriteJSON(w, errorStatus(owner.Code), owner)
	case errors.Is(err, identity.ErrExists):
		apitypes.WriteError(w, http.StatusConflict, apitypes.Conflict, "a workspace with that name already exists")
	case errors.Is(err, errInvalidRequest), errors.Is(err, execution.ErrInvalidFilter), errors.Is(err, execution.ErrInvalidSubmit),
		errors.Is(err, observability.ErrInvalidRange), errors.Is(err, edge.ErrSyncRefused), errors.Is(err, edge.ErrInvalidArguments),
		errors.As(err, &unconvertible):
		apitypes.WriteError(w, http.StatusBadRequest, apitypes.InvalidRequest, err.Error())
	case errors.Is(err, images.ErrNotReady):
		apitypes.WriteError(w, http.StatusConflict, apitypes.Conflict, err.Error())
	case errors.Is(err, images.ErrRegistryUnavailable):
		apitypes.WriteError(w, http.StatusServiceUnavailable, apitypes.Unavailable, err.Error())
	case errors.As(err, &signInProvider), errors.Is(err, identity.ErrSignInUnavailable):
		s.logger.WarnContext(r.Context(), "sign-in provider did not answer", "path", r.URL.Path, "error", err)
		apitypes.WriteError(w, http.StatusServiceUnavailable, apitypes.Unavailable, "the sign-in service did not answer")
	case errors.As(err, &tooLarge), errors.Is(err, execution.ErrPayloadTooLarge):
		apitypes.WriteError(w, http.StatusRequestEntityTooLarge, apitypes.PayloadTooLarge, "the request or a payload in it is too large")
	case errors.Is(err, storage.ErrBucketsUnconfigured):
		apitypes.WriteError(w, http.StatusNotImplemented, apitypes.Unsupported, "this server has no workspace bucket provider")
	case errors.As(err, &unsupported):
		apitypes.WriteError(w, http.StatusNotImplemented, apitypes.Unsupported, unsupported.Error())
	case errors.As(err, &secretMissing):
		apitypes.WriteError(w, http.StatusNotFound, apitypes.NotFound, secretMissing.Error())
	case errors.Is(err, edge.ErrContainerUnreachable):
		apitypes.WriteError(w, http.StatusServiceUnavailable, apitypes.Unavailable, "the container is not running")
	case r.Context().Err() != nil:
		apitypes.WriteError(w, statusClientClosed, apitypes.Unavailable, "the request ended before it was answered")
	default:
		s.logger.ErrorContext(r.Context(), "request failed", "method", r.Method, "path", r.URL.Path, "error", err)
		apitypes.WriteError(w, http.StatusInternalServerError, apitypes.Internal, "internal error")
	}
}

func errorStatus(code apitypes.ErrorCode) int {
	switch code {
	case apitypes.InvalidRequest, apitypes.Unsupported:
		return http.StatusBadRequest
	case apitypes.Unauthenticated:
		return http.StatusUnauthorized
	case apitypes.PaymentRequired:
		return http.StatusPaymentRequired
	case apitypes.Forbidden:
		return http.StatusForbidden
	case apitypes.NotFound:
		return http.StatusNotFound
	case apitypes.Conflict, apitypes.LimitReached, apitypes.TaskNotFinished:
		return http.StatusConflict
	case apitypes.PayloadTooLarge:
		return http.StatusRequestEntityTooLarge
	case apitypes.RateLimited, apitypes.TooManyPendingTasks:
		return http.StatusTooManyRequests
	case apitypes.Unavailable:
		return http.StatusServiceUnavailable
	case apitypes.Internal:
	}
	return http.StatusInternalServerError
}

type refusalUrgency int

const (
	fixTheDefinition refusalUrgency = iota
	pickAnOfferedGPU
	raiseALimit
	payOrChangePlan
)

func writeRefused(w http.ResponseWriter, refused *control.RefusedError) {
	type answer struct {
		urgency refusalUrgency
		status  int
		code    apitypes.ErrorCode
	}
	out := answer{fixTheDefinition, http.StatusBadRequest, apitypes.InvalidRequest}
	for _, r := range refused.Refusals {
		gate := answer{fixTheDefinition, http.StatusBadRequest, apitypes.InvalidRequest}
		switch r.Gate {
		case apitypes.RegionSelection, apitypes.GpuModel:
			gate = answer{payOrChangePlan, http.StatusPaymentRequired, apitypes.PaymentRequired}
		case apitypes.DiskAllowance, apitypes.GpuCount, apitypes.WarmFloor:
			gate = answer{raiseALimit, http.StatusConflict, apitypes.LimitReached}
		case apitypes.GpuUnavailable:
			gate = answer{pickAnOfferedGPU, http.StatusBadRequest, apitypes.Unsupported}
		case apitypes.DiskImage, apitypes.DiskMinimum, apitypes.MissingSecrets:
		}
		if gate.urgency > out.urgency {
			out = gate
		}
	}
	apitypes.WriteJSON(w, out.status, apitypes.Error{Code: out.code, Message: refused.Error(), Refusals: &refused.Refusals})
}
