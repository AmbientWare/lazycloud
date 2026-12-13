package api

import (
	"context"
	"fmt"
	"slices"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/pick"
	"github.com/AmbientWare/lazycloud/internal/schedules"
	"github.com/AmbientWare/lazycloud/internal/secrets"
)

// The defaults of the contract's Limit and PageLimit parameters.
const (
	defaultLimit     = 50
	defaultPageLimit = 100
)

func pageOf[T any](rows []T, limit int, cursor func(T) any) ([]T, *string) {
	rows, more := database.Page(rows, limit)
	if !more {
		return rows, nil
	}
	return rows, new(apitypes.EncodeCursor(cursor(rows[len(rows)-1])))
}

func secretOut(s secrets.Secret) apitypes.Secret {
	used := make([]apitypes.WorkloadRef, len(s.UsedBy))
	for n, u := range s.UsedBy {
		used[n] = apitypes.WorkloadRef{App: u.App, Kind: apitypes.WorkloadKind(u.Kind), Name: u.Workload}
	}
	return apitypes.Secret{Name: s.Name, CreatedAt: s.CreatedAt, UpdatedAt: s.UpdatedAt, UsedBy: used}
}

func (s *server) ListSecrets(ctx context.Context, req ListSecretsRequestObject) (ListSecretsResponseObject, error) {
	ws := workspaceFrom(ctx)
	page, next, err := s.owners.Secrets.List(ctx, ws.ID, pick.Value(req.Params.Cursor), pick.Or(req.Params.Limit, defaultLimit))
	if err != nil {
		return nil, err
	}
	out := ListSecrets200JSONResponse{Secrets: make([]apitypes.Secret, len(page)), NextCursor: pick.NilIfZero(next)}
	for n, secret := range page {
		out.Secrets[n] = secretOut(secret)
	}
	return out, nil
}

func (s *server) GetSecret(ctx context.Context, req GetSecretRequestObject) (GetSecretResponseObject, error) {
	ws := workspaceFrom(ctx)
	secret, err := s.owners.Secrets.Get(ctx, ws.ID, req.Secret)
	if err != nil {
		return nil, err
	}
	return GetSecret200JSONResponse(secretOut(secret)), nil
}

func (s *server) SetSecret(ctx context.Context, req SetSecretRequestObject) (SetSecretResponseObject, error) {
	ws := workspaceFrom(ctx)
	store := s.owners.Secrets.Set
	switch {
	case req.Params.IfNoneMatch != nil:
		store = s.owners.Secrets.Create
	case req.Params.IfMatch != nil:
		store = s.owners.Secrets.Update
	}
	secret, err := store(ctx, ws.ID, req.Secret, req.Body.Value)
	if err != nil {
		return nil, err
	}
	return SetSecret200JSONResponse(secretOut(secret)), nil
}

func (s *server) DeleteSecret(ctx context.Context, req DeleteSecretRequestObject) (DeleteSecretResponseObject, error) {
	ws := workspaceFrom(ctx)
	if err := s.owners.Secrets.Delete(ctx, ws.ID, req.Secret); err != nil {
		return nil, err
	}
	return DeleteSecret204Response{}, nil
}

// grantedFromHere refuses a container a deploy or build that names a secret
// its own release does not list, which would hand that secret to code it runs.
func grantedFromHere(ctx context.Context, named ...*[]string) error {
	c, ok := containerFrom(ctx)
	if !ok {
		return nil
	}
	for _, names := range named {
		for _, name := range pick.Value(names) {
			if !slices.Contains(c.Secrets, name) {
				return &apitypes.Error{Code: apitypes.Forbidden, Message: fmt.Sprintf(
					"a container can only grant the secrets its own workload lists, and %s is not one of them", name)}
			}
		}
	}
	return nil
}

func (s *server) GetSecretValue(ctx context.Context, req GetSecretValueRequestObject) (GetSecretValueResponseObject, error) {
	if c, ok := containerFrom(ctx); ok && !slices.Contains(c.Secrets, req.Secret) {
		return nil, &secrets.NotFoundError{Name: req.Secret}
	}
	ws := workspaceFrom(ctx)
	secret, value, err := s.owners.Secrets.Reveal(ctx, ws.ID, req.Secret)
	if err != nil {
		return nil, err
	}
	return GetSecretValue200JSONResponse{
		Name: secret.Name, Value: value, CreatedAt: secret.CreatedAt, UpdatedAt: secret.UpdatedAt,
	}, nil
}

func scheduleOut(s schedules.Schedule) apitypes.Schedule {
	return apitypes.Schedule{
		Cron: s.Expression, Timezone: apitypes.UTC, NextRunAt: s.NextRunAt,
		LastRunAt: s.LastRunAt, LastTaskId: s.LastTask, LastError: s.LastError,
	}
}
