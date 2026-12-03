// Package secretstest gives tests a random master key and a secrets store
// sealed by one.
package secretstest

import (
	"crypto/rand"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/secrets"
)

// Key returns a new random master key.
func Key(t testing.TB) *secrets.FileKey {
	t.Helper()
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	key, err := secrets.NewFileKey(raw)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// New returns secrets in pool sealed by a new random master key.
func New(t testing.TB, pool *pgxpool.Pool) *secrets.Secrets {
	t.Helper()
	return secrets.NewSecrets(pool, Key(t))
}
