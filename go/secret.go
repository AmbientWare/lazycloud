package lazycloud

import (
	"context"
	"net/http"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

// SecretInfo is a secret as the platform describes it, without its value.
type SecretInfo = api.Secret

// Create stores a new secret. The error has CodeConflict when the workspace
// already has one of its name.
func (s Secret) Create(ctx context.Context, value string) error {
	return s.write(ctx, value, http.Header{"If-None-Match": {"*"}})
}

// Update replaces an existing secret's value.
func (s Secret) Update(ctx context.Context, value string) error {
	return s.write(ctx, value, http.Header{"If-Match": {"*"}})
}

// Set creates the secret or replaces its value.
func (s Secret) Set(ctx context.Context, value string) error { return s.write(ctx, value, nil) }

func (s Secret) write(ctx context.Context, value string, only http.Header) error {
	return tell(ctx, apiRequest{
		method: http.MethodPut, path: []string{"secrets", s.Name}, header: only, body: api.SecretValueUpdate{Value: value},
	})
}

// Get reads the secret's value.
func (s Secret) Get(ctx context.Context) (string, error) {
	secret, err := ask[api.SecretValue](ctx, apiRequest{method: http.MethodGet, path: []string{"secrets", s.Name, "value"}})
	return secret.Value, err
}

// Info is when the secret was written and which workloads use it.
func (s Secret) Info(ctx context.Context) (SecretInfo, error) {
	return ask[SecretInfo](ctx, apiRequest{method: http.MethodGet, path: []string{"secrets", s.Name}})
}

// Delete removes the secret.
func (s Secret) Delete(ctx context.Context) error {
	return tell(ctx, apiRequest{method: http.MethodDelete, path: []string{"secrets", s.Name}})
}
