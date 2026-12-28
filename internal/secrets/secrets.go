// Package secrets owns workspace secrets: names and values sealed at rest,
// and the values a container start resolves. A value is encrypted with its
// own data key, which a master key held outside PostgreSQL wraps.
package secrets

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

// CallbackSigningKey is the secret that signs task callbacks. It is created
// on first use, and users reveal it to verify signatures and set it to
// rotate.
const CallbackSigningKey = "LAZYCLOUD_CALLBACK_SIGNING_KEY"

const (
	reservedPrefix = "LAZYCLOUD_"
	DatabasePrefix = reservedPrefix + "DB_"
)

// ErrDatabaseSecret refuses a user write to a secret the databases owner
// keeps.
var ErrDatabaseSecret error = &apitypes.Error{Code: apitypes.Conflict, Message: "secret names starting with " + DatabasePrefix + " are reserved for databases"}

// NotFoundError names a secret the workspace does not have.
type NotFoundError struct{ Name string }

func (e *NotFoundError) Error() string { return "secret not found: " + e.Name }

// UnreadableError means a stored secret cannot be opened: its master key is
// not held here, or the row does not authenticate.
type UnreadableError struct {
	Name string
	Err  error
}

func (e *UnreadableError) Error() string {
	return fmt.Sprintf("secret %s cannot be read: %v", e.Name, e.Err)
}

func (e *UnreadableError) Unwrap() error { return e.Err }

// Secret is a secret's metadata; values leave the owner only through Reveal
// and Resolve.
type Secret struct {
	Name      string
	CreatedAt time.Time
	UpdatedAt time.Time
	// UsedBy are the workloads whose active release receives the secret.
	UsedBy []Use
}

// Use is a workload that receives a secret.
type Use struct {
	App      string
	Kind     string
	Workload string
}

func (s *Secrets) withUsers(ctx context.Context, workspace identity.WorkspaceID, secrets []Secret) ([]Secret, error) {
	if len(secrets) == 0 {
		return secrets, nil
	}
	names := make([]string, len(secrets))
	index := make(map[string]int, len(secrets))
	for n, secret := range secrets {
		names[n] = secret.Name
		index[secret.Name] = n
		secrets[n].UsedBy = []Use{}
	}
	users, err := receivers(ctx, s.queries, workspace, names)
	if err != nil {
		return nil, err
	}
	for _, u := range users {
		secret := &secrets[index[u.Secret]]
		secret.UsedBy = append(secret.UsedBy, u.Use)
	}
	return secrets, nil
}

type Receiver struct {
	Secret  string
	Use     Use
	Release uuid.UUID
}

func (s *Secrets) Receivers(ctx context.Context, tx pgx.Tx, workspace identity.WorkspaceID, names []string) ([]Receiver, error) {
	return receivers(ctx, s.queries.WithTx(tx), workspace, names)
}

func receivers(ctx context.Context, q *Queries, workspace identity.WorkspaceID, names []string) ([]Receiver, error) {
	rows, err := q.SecretUsers(ctx, SecretUsersParams{WorkspaceID: uuid.UUID(workspace), Names: names})
	if err != nil {
		return nil, fmt.Errorf("read secret users: %w", err)
	}
	out := make([]Receiver, len(rows))
	for n, u := range rows {
		out[n] = Receiver{Secret: u.Secret, Use: Use{App: u.App, Kind: u.Kind, Workload: u.Workload}, Release: u.ReleaseID}
	}
	return out, nil
}

func (s *Secrets) oneWithUsers(ctx context.Context, workspace identity.WorkspaceID, secret Secret) (Secret, error) {
	out, err := s.withUsers(ctx, workspace, []Secret{secret})
	if err != nil {
		return Secret{}, err
	}
	return out[0], nil
}

type Secrets struct {
	pool    *pgxpool.Pool
	queries *Queries
	keys    *FileKey
}

// NewSecrets returns the secrets owner; keys wraps every data key.
func NewSecrets(pool *pgxpool.Pool, keys *FileKey) *Secrets {
	return &Secrets{pool: pool, queries: New(pool), keys: keys}
}

// additionalData binds a ciphertext to its workspace and name, so a row
// copied to another name or workspace fails to open.
func additionalData(workspace identity.WorkspaceID, name string) []byte {
	return []byte("lazycloud-secret:v1\x00" + workspace.String() + "\x00" + name)
}

func (s *Secrets) seal(workspace identity.WorkspaceID, name, value string) (InsertSecretParams, error) {
	e, err := s.keys.seal([]byte(value), additionalData(workspace, name))
	if err != nil {
		return InsertSecretParams{}, err
	}
	return InsertSecretParams{
		WorkspaceID: uuid.UUID(workspace), Name: name, KeyID: e.KeyID, WrappedKey: e.WrappedKey,
		Nonce: e.Box[:gcmNonceSize], Ciphertext: e.Box[gcmNonceSize:],
	}, nil
}

func (s *Secrets) open(workspace identity.WorkspaceID, row SealedSecretsRow) (string, error) {
	box := append(append([]byte(nil), row.Nonce...), row.Ciphertext...)
	value, err := s.keys.open(envelope{KeyID: row.KeyID, WrappedKey: row.WrappedKey, Box: box}, additionalData(workspace, row.Name))
	if err != nil {
		return "", &UnreadableError{Name: row.Name, Err: err}
	}
	return string(value), nil
}

func checkUserOwned(name string) error {
	if OfDatabase(name) {
		return ErrDatabaseSecret
	}
	return nil
}

func checkDatabaseOwned(name string) error {
	if !OfDatabase(name) {
		return apitypes.Invalid("secret name %s does not start with %s", name, DatabasePrefix)
	}
	return nil
}

func checkName(name string) error {
	if err := checkUserOwned(name); err != nil {
		return err
	}
	if strings.HasPrefix(name, reservedPrefix) && name != CallbackSigningKey {
		return apitypes.Invalid("secret name %s is reserved: names starting with %s belong to the platform", name, reservedPrefix)
	}
	return nil
}

func secretOf(name string, created, updated time.Time) Secret {
	return Secret{Name: name, CreatedAt: created, UpdatedAt: updated}
}

// Create stores a new secret. An existing name is a Conflict.
func (s *Secrets) Create(ctx context.Context, workspace identity.WorkspaceID, name, value string) (Secret, error) {
	if err := checkName(name); err != nil {
		return Secret{}, err
	}
	box, err := s.seal(workspace, name, value)
	if err != nil {
		return Secret{}, err
	}
	row, err := s.queries.InsertSecret(ctx, box)
	if errors.Is(err, pgx.ErrNoRows) {
		return Secret{}, &apitypes.Error{Code: apitypes.Conflict, Message: "secret already exists: " + name}
	}
	if err != nil {
		return Secret{}, fmt.Errorf("insert secret: %w", err)
	}
	return s.oneWithUsers(ctx, workspace, secretOf(row.Name, row.CreatedAt, row.UpdatedAt))
}

// Set creates the secret or replaces its value.
func (s *Secrets) Set(ctx context.Context, workspace identity.WorkspaceID, name, value string) (Secret, error) {
	if err := checkName(name); err != nil {
		return Secret{}, err
	}
	box, err := s.seal(workspace, name, value)
	if err != nil {
		return Secret{}, err
	}
	row, err := s.queries.UpsertSecret(ctx, UpsertSecretParams(box))
	if err != nil {
		return Secret{}, fmt.Errorf("upsert secret: %w", err)
	}
	return s.oneWithUsers(ctx, workspace, secretOf(row.Name, row.CreatedAt, row.UpdatedAt))
}

// SetDatabaseSecret creates or rotates a secret of the databases owner in
// its transaction. Users read it and cannot change it.
func (s *Secrets) SetDatabaseSecret(ctx context.Context, tx pgx.Tx, workspace identity.WorkspaceID, name, value string) error {
	if err := checkDatabaseOwned(name); err != nil {
		return err
	}
	box, err := s.seal(workspace, name, value)
	if err != nil {
		return err
	}
	if _, err := s.queries.WithTx(tx).UpsertSecret(ctx, UpsertSecretParams(box)); err != nil {
		return fmt.Errorf("upsert secret: %w", err)
	}
	return nil
}

// Update replaces an existing secret's value. A missing name returns
// *NotFoundError.
func (s *Secrets) Update(ctx context.Context, workspace identity.WorkspaceID, name, value string) (Secret, error) {
	if err := checkUserOwned(name); err != nil {
		return Secret{}, err
	}
	box, err := s.seal(workspace, name, value)
	if err != nil {
		return Secret{}, err
	}
	row, err := s.queries.UpdateSecret(ctx, UpdateSecretParams{
		KeyID: box.KeyID, WrappedKey: box.WrappedKey, Nonce: box.Nonce, Ciphertext: box.Ciphertext,
		WorkspaceID: box.WorkspaceID, Name: name,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return Secret{}, &NotFoundError{Name: name}
	}
	if err != nil {
		return Secret{}, fmt.Errorf("update secret: %w", err)
	}
	return s.oneWithUsers(ctx, workspace, secretOf(row.Name, row.CreatedAt, row.UpdatedAt))
}

// Get returns a secret's metadata.
func (s *Secrets) Get(ctx context.Context, workspace identity.WorkspaceID, name string) (Secret, error) {
	row, err := s.queries.SecretMetadata(ctx, SecretMetadataParams{WorkspaceID: uuid.UUID(workspace), Name: name})
	if errors.Is(err, pgx.ErrNoRows) {
		return Secret{}, &NotFoundError{Name: name}
	}
	if err != nil {
		return Secret{}, fmt.Errorf("read secret: %w", err)
	}
	return s.oneWithUsers(ctx, workspace, secretOf(row.Name, row.CreatedAt, row.UpdatedAt))
}

// Reveal returns a secret and its value. Callers authorize it separately
// from reading metadata.
func (s *Secrets) Reveal(ctx context.Context, workspace identity.WorkspaceID, name string) (Secret, string, error) {
	rows, err := s.queries.SealedSecrets(ctx, SealedSecretsParams{WorkspaceID: uuid.UUID(workspace), Names: []string{name}})
	if err != nil {
		return Secret{}, "", fmt.Errorf("read secret: %w", err)
	}
	if len(rows) == 0 {
		return Secret{}, "", &NotFoundError{Name: name}
	}
	value, err := s.open(workspace, rows[0])
	if err != nil {
		return Secret{}, "", err
	}
	return secretOf(rows[0].Name, rows[0].CreatedAt, rows[0].UpdatedAt), value, nil
}

// Delete removes a secret. A missing name returns *NotFoundError.
func (s *Secrets) Delete(ctx context.Context, workspace identity.WorkspaceID, name string) error {
	if err := checkUserOwned(name); err != nil {
		return err
	}
	return remove(ctx, s.queries, workspace, name)
}

// DeleteDatabaseSecret removes a secret of the databases owner in its
// transaction. A missing name returns *NotFoundError.
func (s *Secrets) DeleteDatabaseSecret(ctx context.Context, tx pgx.Tx, workspace identity.WorkspaceID, name string) error {
	if err := checkDatabaseOwned(name); err != nil {
		return err
	}
	return remove(ctx, s.queries.WithTx(tx), workspace, name)
}

func remove(ctx context.Context, q *Queries, workspace identity.WorkspaceID, name string) error {
	n, err := q.DeleteSecret(ctx, DeleteSecretParams{WorkspaceID: uuid.UUID(workspace), Name: name})
	if err != nil {
		return fmt.Errorf("delete secret: %w", err)
	}
	if n == 0 {
		return &NotFoundError{Name: name}
	}
	return nil
}

// List returns up to limit secrets in name order after cursor, and the
// cursor of the next page when more follow.
func (s *Secrets) List(ctx context.Context, workspace identity.WorkspaceID, cursor string, limit int) ([]Secret, string, error) {
	after := ""
	if err := apitypes.DecodeCursor(cursor, &after); err != nil {
		return nil, "", err
	}
	size := database.PageSize[int32](limit)
	rows, err := s.queries.ListUserSecrets(ctx, ListUserSecretsParams{WorkspaceID: uuid.UUID(workspace), After: after, DatabasePrefix: DatabasePrefix, MaxRows: size + 1})
	if err != nil {
		return nil, "", fmt.Errorf("list secrets: %w", err)
	}
	next := ""
	rows, more := database.Page(rows, size)
	if more {
		next = apitypes.EncodeCursor(rows[len(rows)-1].Name)
	}
	out := make([]Secret, len(rows))
	for n, row := range rows {
		out[n] = secretOf(row.Name, row.CreatedAt, row.UpdatedAt)
	}
	out, err = s.withUsers(ctx, workspace, out)
	if err != nil {
		return nil, "", err
	}
	return out, next, nil
}

// Missing returns the names, in order, that workspace holds no secret by,
// so a deploy refuses what Resolve would refuse at start.
func Missing(ctx context.Context, db DBTX, workspace uuid.UUID, names []string) ([]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	missing, err := New(db).MissingSecrets(ctx, MissingSecretsParams{WorkspaceID: workspace, Names: names})
	if err != nil {
		return nil, fmt.Errorf("read missing secrets: %w", err)
	}
	return missing, nil
}

func UserSecretsChangedAt(ctx context.Context, db DBTX, workspace uuid.UUID, names []string) (*time.Time, error) {
	if len(names) == 0 {
		return nil, nil
	}
	at, err := New(db).SecretsChangedAt(ctx, SecretsChangedAtParams{WorkspaceID: workspace, Names: names, DatabasePrefix: DatabasePrefix})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read when secrets changed: %w", err)
	}
	return &at, nil
}

func OfDatabase(name string) bool { return strings.HasPrefix(name, DatabasePrefix) }

// Resolve returns the values of names in workspace for a container start.
// The first name the workspace lacks returns *NotFoundError.
func (s *Secrets) Resolve(ctx context.Context, workspace identity.WorkspaceID, names []string) (map[string]string, error) {
	if len(names) == 0 {
		return map[string]string{}, nil
	}
	rows, err := s.queries.SealedSecrets(ctx, SealedSecretsParams{WorkspaceID: uuid.UUID(workspace), Names: names})
	if err != nil {
		return nil, fmt.Errorf("read secrets: %w", err)
	}
	values := make(map[string]string, len(rows))
	for _, row := range rows {
		value, err := s.open(workspace, row)
		if err != nil {
			return nil, err
		}
		values[row.Name] = value
	}
	for _, name := range names {
		if _, ok := values[name]; !ok {
			return nil, &NotFoundError{Name: name}
		}
	}
	return values, nil
}

// SigningKey returns the workspace's callback signing key, creating a random
// one the first time.
func (s *Secrets) SigningKey(ctx context.Context, workspace identity.WorkspaceID) (string, error) {
	values, err := s.Resolve(ctx, workspace, []string{CallbackSigningKey})
	var missing *NotFoundError
	if err == nil {
		return values[CallbackSigningKey], nil
	}
	if !errors.As(err, &missing) {
		return "", err
	}
	random, err := identity.RandomSecret(32)
	if err != nil {
		return "", fmt.Errorf("generate signing key: %w", err)
	}
	key := "whsec_" + random
	if _, err := s.Create(ctx, workspace, CallbackSigningKey, key); err != nil {
		if apitypes.CodeOf(err) != apitypes.Conflict {
			return "", err
		}
		values, err := s.Resolve(ctx, workspace, []string{CallbackSigningKey})
		if err != nil {
			return "", err
		}
		return values[CallbackSigningKey], nil
	}
	return key, nil
}

// Used names every secret a workload's containers read: those its spec
// lists and those keying its cloud bucket volumes.
func Used(spec apitypes.WorkloadSpec) []string {
	names := slices.Clone(pick.Value(spec.Secrets))
	for _, v := range pick.Value(spec.Volumes) {
		if b := v.CloudBucket; b != nil {
			names = append(names, b.AccessKeySecret, b.SecretKeySecret)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}
