package databases

import (
	"context"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/secrets"
)

type CredentialName string

// DefaultCredential is the engine's own user, which every database has.
const DefaultCredential CredentialName = "default"

type Access string

const (
	AccessAdmin     Access = "admin"
	AccessReadWrite Access = "read_write"
	AccessReadOnly  Access = "read_only"
)

type CredentialState string

const (
	CredentialApplying CredentialState = "applying"
	CredentialReady    CredentialState = "ready"
	CredentialFailed   CredentialState = "failed"
)

type Credential struct {
	Name     CredentialName
	Access   Access
	Default  bool
	Username string
	State    CredentialState
	Message  string
	// PublicURLSecret and PublicReadURLSecret are nil while their address is
	// closed.
	PublicURLSecret, PublicReadURLSecret *string
	CreatedAt, RotatedAt                 time.Time
}

type CredentialPage struct {
	Credentials []Credential
	NextCursor  *string
}

type Rotation struct {
	Credential Credential
	Restarted  []execution.ReceivingWorkload
}

// CredentialSecrets are the workspace secrets of one credential. Password is
// the default credential's alone.
type CredentialSecrets struct {
	URL, ReadURL, PublicURL, PublicReadURL string
	Password                               *string
}

func (s CredentialSecrets) all() []string {
	out := []string{s.URL, s.ReadURL, s.PublicURL, s.PublicReadURL}
	if s.Password != nil {
		out = append(out, *s.Password)
	}
	return out
}

// A credential's secrets put "__" between the database's name and its own,
// which no database name gives because none holds "--".
func SecretsOf(database string, credential CredentialName) CredentialSecrets {
	stem := secrets.DatabasePrefix + strings.ToUpper(strings.ReplaceAll(database, "-", "_"))
	if credential != DefaultCredential {
		return CredentialSecrets{
			URL: stem + "__" + strings.ToUpper(string(credential)) + "_URL", ReadURL: stem + "__" + strings.ToUpper(string(credential)) + "_RO_URL",
			PublicURL:     stem + "__" + strings.ToUpper(string(credential)) + "_PUBLIC_URL",
			PublicReadURL: stem + "__" + strings.ToUpper(string(credential)) + "_RO_PUBLIC_URL",
		}
	}
	return CredentialSecrets{
		URL: stem + "_URL", ReadURL: stem + "_RO_URL", PublicURL: stem + "_PUBLIC_URL", PublicReadURL: stem + "_RO_PUBLIC_URL",
		Password: new(stem + "_PASSWORD"),
	}
}

var credentialNamePattern = regexp.MustCompile(`^[a-z]([a-z0-9_]{0,29}[a-z0-9])?$`)

// Postgres keeps the names of its predefined roles and the role keywords;
// the engines know the others as their own users.
func checkCredentialName(name CredentialName) error {
	n := string(name)
	switch {
	case !credentialNamePattern.MatchString(n):
		return apitypes.Invalid("a credential name is 1 to 31 lower-case letters, digits and underscores, starts with a letter and ends with a letter or digit")
	case strings.Contains(n, "__"):
		return apitypes.Invalid("a credential name cannot hold __, which parts the database's name from the credential's in its secrets")
	case strings.HasSuffix(n, "_ro"):
		return apitypes.Invalid("a credential name cannot end in _ro, which names a credential's read URL")
	case strings.HasSuffix(n, "_public"):
		return apitypes.Invalid("a credential name cannot end in _public, which names a credential's URL on the internet")
	case strings.HasPrefix(n, engineUser), strings.HasPrefix(n, "pg_"),
		slices.Contains([]string{string(DefaultCredential), "postgres", "public", "none", "current_user", "current_role", "session_user"}, n):
		return apitypes.Invalid("the engine keeps the name %s", n)
	}
	return nil
}

func checkAccess(access Access) error {
	switch access {
	case AccessAdmin, AccessReadWrite, AccessReadOnly:
		return nil
	}
	return apitypes.Invalid("unknown credential access %q", access)
}

func (e engine) username(name CredentialName) string {
	if name == DefaultCredential {
		return e.owner
	}
	return string(name)
}

const scramIterations = 4096

// verifier is what the engine stores of a password: Postgres's
// SCRAM-SHA-256 secret, or the SHA-256 Valkey's ACL takes after "#".
func (e engine) verifier(password string) (string, error) {
	if e.name == apitypes.Valkey {
		sum := sha256.Sum256([]byte(password))
		return "#" + hex.EncodeToString(sum[:]), nil
	}
	salt := make([]byte, 16)
	_, _ = rand.Read(salt) // crypto/rand.Read never returns an error.
	salted, err := pbkdf2.Key(sha256.New, password, salt, scramIterations, sha256.Size)
	if err != nil {
		return "", fmt.Errorf("derive the password's key: %w", err)
	}
	keyed := func(message string) []byte {
		mac := hmac.New(sha256.New, salted)
		mac.Write([]byte(message))
		return mac.Sum(nil)
	}
	stored := sha256.Sum256(keyed("Client Key"))
	b64 := base64.StdEncoding.EncodeToString
	return fmt.Sprintf("SCRAM-SHA-256$%d:%s$%s:%s", scramIterations, b64(salt), b64(stored[:]), b64(keyed("Server Key"))), nil
}

func credentialBinding(id uuid.UUID) string { return "database-credential:" + id.String() }

func engineBinding(id uuid.UUID) string { return "database-engine:" + id.String() }

// insertCredential runs under the database's row lock, which keeps the
// credentials version growing one change at a time.
func (d *Databases) insertCredential(ctx context.Context, q *Queries, root uuid.UUID, e engine, name CredentialName, access Access, password string) error {
	version, err := q.NextCredentialsVersion(ctx, root)
	if err != nil {
		return fmt.Errorf("count the change to the credentials: %w", err)
	}
	id, err := uuid.NewV7()
	if err != nil {
		return fmt.Errorf("make a credential id: %w", err)
	}
	verifier, sealed, err := d.seal(ctx, e, id, password)
	if err != nil {
		return err
	}
	err = q.InsertCredential(ctx, InsertCredentialParams{
		ID: id, DatabaseID: root, Name: string(name), Access: string(access), IsDefault: name == DefaultCredential,
		Password: sealed, Verifier: verifier, Version: version,
	})
	if err != nil {
		return fmt.Errorf("insert credential %s: %w", name, err)
	}
	return nil
}

func (d *Databases) seal(ctx context.Context, e engine, id uuid.UUID, password string) (verifier string, sealed []byte, err error) {
	if verifier, err = e.verifier(password); err != nil {
		return "", nil, err
	}
	if sealed, err = d.secrets.Seal(ctx, credentialBinding(id), []byte(password)); err != nil {
		return "", nil, fmt.Errorf("seal the password: %w", err)
	}
	return verifier, sealed, nil
}

// setUpCredentials gives a database its engine password and its default
// credential of password.
func (d *Databases) setUpCredentials(ctx context.Context, q *Queries, root uuid.UUID, e engine, password string) error {
	sealed, err := d.secrets.Seal(ctx, engineBinding(root), []byte(rand.Text()))
	if err != nil {
		return fmt.Errorf("seal the engine password: %w", err)
	}
	if err := q.SetEnginePassword(ctx, SetEnginePasswordParams{ID: root, EnginePassword: sealed}); err != nil {
		return fmt.Errorf("store the engine password: %w", err)
	}
	return d.insertCredential(ctx, q, root, e, DefaultCredential, AccessAdmin, password)
}

// project writes every URL secret of the database from its credentials, its
// replica and its public addresses, and deletes those of addresses it no
// longer has. Its caller holds the database's row lock and has made the
// change in the same transaction, so the secrets never name a password,
// address or replica the database does not have.
func (d *Databases) project(ctx context.Context, tx pgx.Tx, q *Queries, root LockDatabaseRow) error {
	workspace := identity.WorkspaceID(root.WorkspaceID)
	e, err := engineNamed(apitypes.DatabaseEngine(root.Engine))
	if err != nil {
		return err
	}
	host, err := hostOf(root.Name)
	if err != nil {
		return err
	}
	readHost := ""
	if root.Replicas > 0 {
		if readHost, err = hostOf(readAlias(root.Name)); err != nil {
			return err
		}
	}
	publicHost, publicReadHost, port := "", "", 0
	if public, err := d.publicID(ctx, q, workspace, root.Name); err != nil {
		return err
	} else if public != nil {
		address, edgePort, err := d.tcpEdge()
		if err != nil {
			return err
		}
		publicHost, port = address.Host(*public, e.port), edgePort
		if read, err := d.publicID(ctx, q, workspace, readAlias(root.Name)); err != nil {
			return err
		} else if read != nil && root.Replicas > 0 {
			publicReadHost = address.Host(*read, e.port)
		}
	}
	credentials, err := q.DatabaseCredentials(ctx, root.ID)
	if err != nil {
		return fmt.Errorf("read the credentials of database %s: %w", root.ID, err)
	}
	for _, c := range credentials {
		password, err := d.secrets.Open(ctx, credentialBinding(c.ID), c.Password)
		if err != nil {
			return fmt.Errorf("open the password of credential %s: %w", c.Name, err)
		}
		user, names := e.username(CredentialName(c.Name)), SecretsOf(root.Name, CredentialName(c.Name))
		values := map[string]string{names.URL: e.url(host, e.port, user, string(password), false)}
		if readHost != "" {
			values[names.ReadURL] = e.url(readHost, e.port, user, string(password), false)
		}
		if publicHost != "" {
			values[names.PublicURL] = e.url(publicHost, port, user, string(password), true)
		}
		if publicReadHost != "" {
			values[names.PublicReadURL] = e.url(publicReadHost, port, user, string(password), true)
		}
		if names.Password != nil {
			values[*names.Password] = string(password)
		}
		for _, name := range names.all() {
			value, held := values[name]
			if !held {
				if err := d.dropSecret(ctx, tx, q, workspace, root.Name, name); err != nil {
					return err
				}
				continue
			}
			if err := d.secrets.SetDatabaseSecret(ctx, tx, workspace, name, value); err != nil {
				return err
			}
		}
	}
	return nil
}

func (d *Databases) publicID(ctx context.Context, q *Queries, workspace identity.WorkspaceID, alias string) (*uuid.UUID, error) {
	id, err := q.PublicID(ctx, PublicIDParams{WorkspaceID: uuid.UUID(workspace), Alias: alias})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the public address of %s: %w", alias, err)
	}
	return id, nil
}

func (d *Databases) dropCredentialSecrets(ctx context.Context, tx pgx.Tx, q *Queries, workspace identity.WorkspaceID, database string, name CredentialName) error {
	for _, secret := range SecretsOf(database, name).all() {
		if err := d.dropSecret(ctx, tx, q, workspace, database, secret); err != nil {
			return err
		}
	}
	return nil
}

// dropSecret deletes a secret of database's unless another database keeps
// its URL in it: a database named before the -ro and -public suffixes were
// refused has the URL secret that another's read or public URL would take.
func (d *Databases) dropSecret(ctx context.Context, tx pgx.Tx, q *Queries, workspace identity.WorkspaceID, database, secret string) error {
	names := SecretsOf(database, DefaultCredential)
	rival := map[string]string{
		names.ReadURL: readAlias(database), names.PublicURL: database + publicSuffix, names.PublicReadURL: readAlias(database) + publicSuffix,
	}[secret]
	if rival != "" {
		_, err := q.LiveDatabaseNamed(ctx, LiveDatabaseNamedParams{WorkspaceID: uuid.UUID(workspace), Name: rival})
		if err == nil {
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read database name: %w", err)
		}
	}
	return d.deleteSecret(ctx, tx, workspace, secret)
}

var (
	ErrCredentialNotFound error = &apitypes.Error{Code: apitypes.NotFound, Message: "credential not found"}
	ErrDefaultCredential  error = &apitypes.Error{Code: apitypes.Conflict, Message: "the default credential is the engine's own user; rotate it instead"}
	ErrCredentialsPending error = &apitypes.Error{
		Code: apitypes.Unavailable, Message: "the database's machines are updating before it can change; try again in a few minutes",
	}
)

func credentialTaken(name CredentialName) error {
	return &apitypes.Error{Code: apitypes.Conflict, Message: "the database has a credential named " + string(name)}
}

func (d *Databases) credentialDatabase(ctx context.Context, q *Queries, workspace identity.WorkspaceID, id ID) (CredentialDatabaseRow, engine, error) {
	row, err := q.CredentialDatabase(ctx, CredentialDatabaseParams{WorkspaceID: uuid.UUID(workspace), ID: uuid.UUID(id), ReadAliasSuffix: readAliasSuffix})
	if errors.Is(err, pgx.ErrNoRows) {
		return CredentialDatabaseRow{}, engine{}, ErrNotFound
	}
	if err != nil {
		return CredentialDatabaseRow{}, engine{}, fmt.Errorf("read database %s: %w", id, err)
	}
	e, err := engineNamed(apitypes.DatabaseEngine(row.Engine))
	return row, e, err
}

// ListCredentials pages the database's credentials by name.
func (d *Databases) ListCredentials(ctx context.Context, workspace identity.WorkspaceID, id ID, cursor string, limit int) (CredentialPage, error) {
	var after string
	if err := apitypes.DecodeCursor(cursor, &after); err != nil {
		return CredentialPage{}, err
	}
	db, e, err := d.credentialDatabase(ctx, d.queries, workspace, id)
	if err != nil {
		return CredentialPage{}, err
	}
	size := database.PageSize[int32](limit)
	rows, err := d.queries.CredentialPage(ctx, CredentialPageParams{DatabaseID: db.ID, AfterName: after, MaxRows: size + 1})
	if err != nil {
		return CredentialPage{}, fmt.Errorf("list the credentials of database %s: %w", id, err)
	}
	rows, more := database.Page(rows, size)
	all := make([]DatabaseCredentialsRow, len(rows))
	for n, row := range rows {
		all[n] = DatabaseCredentialsRow(row)
	}
	out := CredentialPage{}
	if out.Credentials, err = d.credentialViews(ctx, db, e, all); err != nil {
		return CredentialPage{}, err
	}
	if more {
		out.NextCursor = new(apitypes.EncodeCursor(all[len(all)-1].Name))
	}
	return out, nil
}

func (d *Databases) GetCredential(ctx context.Context, workspace identity.WorkspaceID, id ID, name CredentialName) (Credential, error) {
	return d.readCredential(ctx, d.queries, workspace, id, name)
}

func (d *Databases) readCredential(ctx context.Context, q *Queries, workspace identity.WorkspaceID, id ID, name CredentialName) (Credential, error) {
	db, e, err := d.credentialDatabase(ctx, q, workspace, id)
	if err != nil {
		return Credential{}, err
	}
	row, err := q.CredentialNamed(ctx, CredentialNamedParams{DatabaseID: db.ID, Name: string(name)})
	if errors.Is(err, pgx.ErrNoRows) {
		return Credential{}, ErrCredentialNotFound
	}
	if err != nil {
		return Credential{}, fmt.Errorf("read credential %s: %w", name, err)
	}
	views, err := d.credentialViews(ctx, db, e, []DatabaseCredentialsRow{DatabaseCredentialsRow(row)})
	if err != nil {
		return Credential{}, err
	}
	return views[0], nil
}

// A Postgres primary holds every role and its standby takes them from it,
// so the primary alone says whether a change took; each Valkey node holds
// its own users, so every node that serves must have taken it.
func (d *Databases) credentialViews(ctx context.Context, db CredentialDatabaseRow, e engine, rows []DatabaseCredentialsRow) ([]Credential, error) {
	reports, err := d.queries.CredentialReports(ctx, db.ID)
	if err != nil {
		return nil, fmt.Errorf("read what the nodes of database %s applied: %w", db.ID, err)
	}
	if e.name == apitypes.Postgres {
		reports = slices.DeleteFunc(reports, func(r CredentialReportsRow) bool { return !r.IsPrimary })
	}
	out := make([]Credential, len(rows))
	for n, row := range rows {
		name := CredentialName(row.Name)
		c := Credential{
			Name: name, Access: Access(row.Access), Default: row.IsDefault, Username: e.username(name), State: CredentialReady,
			CreatedAt: row.CreatedAt, RotatedAt: row.RotatedAt,
		}
		names := SecretsOf(db.Name, name)
		if db.Public {
			c.PublicURLSecret = &names.PublicURL
			if db.PublicRead && db.Replicas > 0 {
				c.PublicReadURLSecret = &names.PublicReadURL
			}
		}
		if len(reports) == 0 {
			c.State = CredentialApplying
		}
		for _, r := range reports {
			switch {
			case r.CredentialsApplied < row.Version:
				c.State = CredentialApplying
			case c.State == CredentialReady && slices.Contains(r.CredentialsFailed, c.Username):
				c.State, c.Message = CredentialFailed, fmt.Sprintf("the database has a user named %s that LazyCloud did not make; drop it or choose another name", c.Username)
			}
		}
		if c.State == CredentialApplying {
			c.Message = ""
		}
		out[n] = c
	}
	return out, nil
}

func (d *Databases) CreateCredential(ctx context.Context, workspace identity.WorkspaceID, id ID, name CredentialName, access Access) (Credential, error) {
	if err := checkCredentialName(name); err != nil {
		return Credential{}, err
	}
	if err := checkAccess(access); err != nil {
		return Credential{}, err
	}
	err := d.change(ctx, workspace, id, "add a credential to", func(tx pgx.Tx, q *Queries, row LockDatabaseRow) error {
		e, err := engineNamed(apitypes.DatabaseEngine(row.Engine))
		if err != nil {
			return err
		}
		count, err := q.CountCredentials(ctx, row.ID)
		if err != nil {
			return fmt.Errorf("count the credentials: %w", err)
		}
		if int(count) >= d.config.MaxCredentials {
			return &apitypes.Error{Code: apitypes.LimitReached, Message: fmt.Sprintf("a database has at most %d credentials", d.config.MaxCredentials)}
		}
		if _, err := q.CredentialNamed(ctx, CredentialNamedParams{DatabaseID: row.ID, Name: string(name)}); err == nil {
			return credentialTaken(name)
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read credential %s: %w", name, err)
		}
		if err := d.insertCredential(ctx, q, row.ID, e, name, access, rand.Text()); err != nil {
			return err
		}
		return d.project(ctx, tx, q, row)
	})
	if err != nil {
		return Credential{}, err
	}
	return d.GetCredential(ctx, workspace, id, name)
}

// RotateCredential replaces the containers of the workloads that receive
// the credential's secrets in the transaction that changes them, so no
// container starts with the old password once the rotation commits.
func (d *Databases) RotateCredential(ctx context.Context, workspace identity.WorkspaceID, id ID, name CredentialName) (Rotation, error) {
	var out Rotation
	err := d.change(ctx, workspace, id, "rotate a credential of", func(tx pgx.Tx, q *Queries, row LockDatabaseRow) error {
		e, err := engineNamed(apitypes.DatabaseEngine(row.Engine))
		if err != nil {
			return err
		}
		c, err := q.CredentialNamed(ctx, CredentialNamedParams{DatabaseID: row.ID, Name: string(name)})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrCredentialNotFound
		}
		if err != nil {
			return fmt.Errorf("read credential %s: %w", name, err)
		}
		version, err := q.NextCredentialsVersion(ctx, row.ID)
		if err != nil {
			return fmt.Errorf("count the change to the credentials: %w", err)
		}
		verifier, sealed, err := d.seal(ctx, e, c.ID, rand.Text())
		if err != nil {
			return err
		}
		if err := q.RotateCredential(ctx, RotateCredentialParams{ID: c.ID, Password: sealed, Verifier: verifier, Version: version}); err != nil {
			return fmt.Errorf("rotate credential %s: %w", name, err)
		}
		if err := d.project(ctx, tx, q, row); err != nil {
			return err
		}
		out.Restarted, err = d.execution.ReplaceContainersReceiving(ctx, tx, workspace, SecretsOf(row.Name, name).all())
		return err
	})
	if err != nil {
		return Rotation{}, err
	}
	out.Credential, err = d.GetCredential(ctx, workspace, id, name)
	return out, err
}

// DeleteCredential refuses while a workload's active release receives one
// of the credential's secrets, whose next container could not start.
func (d *Databases) DeleteCredential(ctx context.Context, workspace identity.WorkspaceID, id ID, name CredentialName) error {
	return d.change(ctx, workspace, id, "delete a credential of", func(tx pgx.Tx, q *Queries, row LockDatabaseRow) error {
		c, err := q.CredentialNamed(ctx, CredentialNamedParams{DatabaseID: row.ID, Name: string(name)})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrCredentialNotFound
		}
		if err != nil {
			return fmt.Errorf("read credential %s: %w", name, err)
		}
		if c.IsDefault {
			return ErrDefaultCredential
		}
		for _, secret := range SecretsOf(row.Name, name).all() {
			held, err := d.secrets.Get(ctx, workspace, secret)
			if _, gone := errors.AsType[*secrets.NotFoundError](err); gone {
				continue
			}
			if err != nil {
				return err
			}
			if len(held.UsedBy) > 0 {
				use := held.UsedBy[0]
				return &apitypes.Error{Code: apitypes.Conflict, Message: fmt.Sprintf(
					"%s %s of app %s receives the secret %s; deploy it without the credential first", use.Kind, use.Workload, use.App, secret)}
			}
		}
		if _, err := q.NextCredentialsVersion(ctx, row.ID); err != nil {
			return fmt.Errorf("count the change to the credentials: %w", err)
		}
		if err := q.DeleteCredential(ctx, c.ID); err != nil {
			return fmt.Errorf("delete credential %s: %w", name, err)
		}
		return d.dropCredentialSecrets(ctx, tx, q, workspace, row.Name, name)
	})
}

// nodeSecrets is what every node of a database must hold.
func (d *Databases) nodeSecrets(ctx context.Context, q *Queries, root uuid.UUID, e engine) (NodeSecrets, error) {
	sealed, err := q.EnginePassword(ctx, root)
	if err != nil {
		return NodeSecrets{}, fmt.Errorf("read the engine password of database %s: %w", root, err)
	}
	if sealed == nil {
		return NodeSecrets{}, nil
	}
	password, err := d.secrets.Open(ctx, engineBinding(root), sealed)
	if err != nil {
		return NodeSecrets{}, fmt.Errorf("open the engine password of database %s: %w", root, err)
	}
	rows, err := q.DatabaseCredentials(ctx, root)
	if err != nil {
		return NodeSecrets{}, fmt.Errorf("read the credentials of database %s: %w", root, err)
	}
	out := NodeSecrets{EnginePassword: string(password), Credentials: make([]NodeCredential, len(rows))}
	for n, row := range rows {
		out.Credentials[n] = NodeCredential{Username: e.username(CredentialName(row.Name)), Access: Access(row.Access), Verifier: row.Verifier}
	}
	return out, nil
}

// TakeUpCredentials gives each database made before credentials existed its
// engine password and a default credential of the password it has, so its
// URLs keep working, and deploys each of its nodes again, whose start
// command then signs in as the engine user. It waits until every host of
// the database runs an agent whose supervisor hands a node its credentials,
// since an older one cannot start the new command. The nodes restart
// together: a node on the new command cannot sign in to one on the old.
func (d *Databases) TakeUpCredentials(ctx context.Context, logger *slog.Logger) (int, error) {
	taken := 0
	var after uuid.UUID
	for ctx.Err() == nil {
		rows, err := d.queries.DatabasesWithoutCredentials(ctx, DatabasesWithoutCredentialsParams{
			After: after, Feature: string(compute.AgentDatabaseCredentials), MaxRows: passBatch,
		})
		if err != nil {
			return taken, fmt.Errorf("read databases without credentials: %w", err)
		}
		for _, row := range rows {
			switch err := d.takeUpCredentials(ctx, identity.WorkspaceID(row.WorkspaceID), ID(row.ID)); {
			case err == nil:
				taken++
			case ctx.Err() != nil:
				return taken, err
			default:
				logger.WarnContext(ctx, "giving a database its credentials failed", "database", row.ID.String(), "error", err)
			}
		}
		if len(rows) < passBatch {
			break
		}
		after = rows[len(rows)-1].ID
	}
	return taken, nil
}

func (d *Databases) takeUpCredentials(ctx context.Context, workspace identity.WorkspaceID, id ID) error {
	return d.change(ctx, workspace, id, "give credentials to", func(tx pgx.Tx, q *Queries, row LockDatabaseRow) error {
		if _, err := q.CredentialNamed(ctx, CredentialNamedParams{DatabaseID: row.ID, Name: string(DefaultCredential)}); err == nil {
			return nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read the default credential: %w", err)
		}
		e, err := runnableEngine(row.Engine, row.MajorVersion)
		if err != nil {
			return err
		}
		_, password, err := d.secrets.Reveal(ctx, workspace, *SecretsOf(row.Name, DefaultCredential).Password)
		if err != nil {
			return fmt.Errorf("read the password of database %s: %w", row.Name, err)
		}
		if err := d.setUpCredentials(ctx, q, row.ID, e, password); err != nil {
			return err
		}
		c, err := d.cluster(ctx, q, row)
		if err != nil {
			return err
		}
		for _, n := range c.nodes() {
			size, err := sizeNamed(n.Size)
			if err != nil {
				return err
			}
			if err := d.deployNode(ctx, tx, c, n, size); err != nil {
				return err
			}
		}
		return nil
	})
}
