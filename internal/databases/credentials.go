package databases

import (
	"bytes"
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
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/secrets"
)

type CredentialName string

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
	Name                                 CredentialName
	Access                               Access
	Default                              bool
	Username                             string
	State                                CredentialState
	Message                              string
	PublicURLSecret, PublicReadURLSecret *string
	CreatedAt, RotatedAt                 time.Time
}

type CredentialPage struct {
	Credentials []Credential
	NextCursor  *string
}

type Rotation struct {
	Credential Credential
	Restarted  []secrets.Use
}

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

func bumpCredentials(ctx context.Context, q *Queries, root uuid.UUID) (int64, error) {
	version, err := q.NextCredentialsVersion(ctx, root)
	if err != nil {
		return 0, fmt.Errorf("count the change to the credentials: %w", err)
	}
	return version, nil
}

func namedCredential(ctx context.Context, q *Queries, root uuid.UUID, name CredentialName) (DatabaseCredential, error) {
	c, err := q.CredentialNamed(ctx, CredentialNamedParams{DatabaseID: root, Name: string(name)})
	if errors.Is(err, pgx.ErrNoRows) {
		return DatabaseCredential{}, ErrCredentialNotFound
	}
	if err != nil {
		return DatabaseCredential{}, fmt.Errorf("read credential %s: %w", name, err)
	}
	return c, nil
}

func (d *Databases) insertCredential(ctx context.Context, q *Queries, root uuid.UUID, e engine, name CredentialName, access Access, password string) error {
	version, err := bumpCredentials(ctx, q, root)
	if err != nil {
		return err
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
	if root.HighAvailability {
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
		} else if read != nil && root.HighAvailability {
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

func (d *Databases) dropSecret(ctx context.Context, tx pgx.Tx, q *Queries, workspace identity.WorkspaceID, database, secret string) error {
	names := SecretsOf(database, DefaultCredential)
	rival := map[string]string{
		names.ReadURL: readAlias(database), names.PublicURL: database + publicSuffix, names.PublicReadURL: readAlias(database) + publicSuffix,
	}[secret]
	if rival != "" {
		if live, err := databaseLive(ctx, q, workspace, rival); err != nil || live {
			return err
		}
	}
	err := d.secrets.DeleteDatabaseSecret(ctx, tx, workspace, secret)
	if _, gone := errors.AsType[*secrets.NotFoundError](err); err != nil && !gone {
		return err
	}
	return nil
}

func databaseLive(ctx context.Context, q *Queries, workspace identity.WorkspaceID, name string) (bool, error) {
	_, err := q.LiveDatabaseNamed(ctx, LiveDatabaseNamedParams{WorkspaceID: uuid.UUID(workspace), Name: name})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read database name: %w", err)
	}
	return true, nil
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

func (d *Databases) credentialDatabase(ctx context.Context, workspace identity.WorkspaceID, id ID) (CredentialDatabaseRow, engine, error) {
	row, err := d.queries.CredentialDatabase(ctx, CredentialDatabaseParams{WorkspaceID: uuid.UUID(workspace), ID: uuid.UUID(id), ReadAliasSuffix: readAliasSuffix})
	if errors.Is(err, pgx.ErrNoRows) {
		return CredentialDatabaseRow{}, engine{}, ErrNotFound
	}
	if err != nil {
		return CredentialDatabaseRow{}, engine{}, fmt.Errorf("read database %s: %w", id, err)
	}
	e, err := engineNamed(apitypes.DatabaseEngine(row.Engine))
	return row, e, err
}

func (d *Databases) ListCredentials(ctx context.Context, workspace identity.WorkspaceID, id ID, cursor string, limit int) (CredentialPage, error) {
	var after credentialCursor
	if err := apitypes.DecodeCursor(cursor, &after); err != nil {
		return CredentialPage{}, err
	}
	db, e, err := d.credentialDatabase(ctx, workspace, id)
	if err != nil {
		return CredentialPage{}, err
	}
	size := database.PageSize[int32](limit)
	rows, err := d.queries.CredentialPage(ctx, CredentialPageParams{DatabaseID: db.ID, AfterCustom: after.Custom, AfterName: after.Name, MaxRows: size + 1})
	if err != nil {
		return CredentialPage{}, fmt.Errorf("list the credentials of database %s: %w", id, err)
	}
	rows, more := database.Page(rows, size)
	out := CredentialPage{}
	if out.Credentials, err = d.credentialViews(ctx, db, e, rows); err != nil {
		return CredentialPage{}, err
	}
	if more {
		last := rows[len(rows)-1]
		out.NextCursor = new(apitypes.EncodeCursor(credentialCursor{Custom: !last.IsDefault, Name: last.Name}))
	}
	return out, nil
}

type credentialCursor struct {
	Custom bool   `json:"custom"`
	Name   string `json:"name"`
}

func (d *Databases) GetCredential(ctx context.Context, workspace identity.WorkspaceID, id ID, name CredentialName) (Credential, error) {
	db, e, err := d.credentialDatabase(ctx, workspace, id)
	if err != nil {
		return Credential{}, err
	}
	row, err := namedCredential(ctx, d.queries, db.ID, name)
	if err != nil {
		return Credential{}, err
	}
	views, err := d.credentialViews(ctx, db, e, []DatabaseCredential{row})
	if err != nil {
		return Credential{}, err
	}
	return views[0], nil
}

// A Postgres primary holds every role and its standby takes them from it,
// so the primary alone says whether a change took; each Valkey node holds
// its own users, so every node that serves must have taken it.
func servingReports(ctx context.Context, q *Queries, root uuid.UUID, e engine) ([]CredentialReportsRow, error) {
	reports, err := q.CredentialReports(ctx, root)
	if err != nil {
		return nil, fmt.Errorf("read what the nodes of database %s applied: %w", root, err)
	}
	if e.name == apitypes.Postgres {
		reports = slices.DeleteFunc(reports, func(r CredentialReportsRow) bool { return !r.IsPrimary })
	}
	return reports, nil
}

func credentialState(reports []CredentialReportsRow, version int64, username string) (CredentialState, string) {
	if len(reports) == 0 {
		return CredentialApplying, ""
	}
	state, message := CredentialReady, ""
	for _, r := range reports {
		switch {
		case r.CredentialsApplied < version:
			return CredentialApplying, ""
		case slices.Contains(r.CredentialsFailed, username):
			state, message = CredentialFailed, fmt.Sprintf("the database has a user named %s that LazyCloud did not make; drop it or choose another name", username)
		}
	}
	return state, message
}

func (d *Databases) credentialViews(ctx context.Context, db CredentialDatabaseRow, e engine, rows []DatabaseCredential) ([]Credential, error) {
	reports, err := servingReports(ctx, d.queries, db.ID, e)
	if err != nil {
		return nil, err
	}
	out := make([]Credential, len(rows))
	for n, row := range rows {
		name := CredentialName(row.Name)
		c := Credential{
			Name: name, Access: Access(row.Access), Default: row.IsDefault, Username: e.username(name),
			CreatedAt: row.CreatedAt, RotatedAt: row.RotatedAt,
		}
		c.State, c.Message = credentialState(reports, row.Version, c.Username)
		names := SecretsOf(db.Name, name)
		if db.Public {
			c.PublicURLSecret = &names.PublicURL
			if db.PublicRead && db.HighAvailability {
				c.PublicReadURLSecret = &names.PublicReadURL
			}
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
		if err := credentialsTaken(ctx, q, row.ID); err != nil {
			return err
		}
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
		switch _, err := namedCredential(ctx, q, row.ID, name); {
		case err == nil:
			return credentialTaken(name)
		case !errors.Is(err, ErrCredentialNotFound):
			return err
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

func (d *Databases) RotateCredential(ctx context.Context, workspace identity.WorkspaceID, id ID, name CredentialName) (Rotation, error) {
	var out Rotation
	err := d.change(ctx, workspace, id, "rotate a credential of", func(tx pgx.Tx, q *Queries, row LockDatabaseRow) error {
		if err := credentialsTaken(ctx, q, row.ID); err != nil {
			return err
		}
		e, err := engineNamed(apitypes.DatabaseEngine(row.Engine))
		if err != nil {
			return err
		}
		c, err := namedCredential(ctx, q, row.ID, name)
		if err != nil {
			return err
		}
		version, err := bumpCredentials(ctx, q, row.ID)
		if err != nil {
			return err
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
		receivers, err := d.secrets.Receivers(ctx, tx, workspace, SecretsOf(row.Name, name).all())
		if err != nil {
			return err
		}
		receivers = slices.CompactFunc(receivers, func(a, b secrets.Receiver) bool { return a.Release == b.Release })
		out.Restarted = make([]secrets.Use, len(receivers))
		for n, r := range receivers {
			out.Restarted[n] = r.Use
		}
		return nil
	})
	if err != nil {
		return Rotation{}, err
	}
	out.Credential, err = d.GetCredential(ctx, workspace, id, name)
	return out, err
}

// restartReceivers runs under the database's row lock in the transaction
// that stores a node's report, so each rotation's containers are replaced
// once, after the nodes that serve took its password.
func (d *Databases) restartReceivers(ctx context.Context, tx pgx.Tx, q *Queries, root LockDatabaseRow) error {
	pending, err := q.RestartsPending(ctx, root.ID)
	if err != nil {
		return fmt.Errorf("read the rotations of database %s: %w", root.ID, err)
	}
	if len(pending) == 0 {
		return nil
	}
	e, err := engineNamed(apitypes.DatabaseEngine(root.Engine))
	if err != nil {
		return err
	}
	reports, err := servingReports(ctx, q, root.ID, e)
	if err != nil {
		return err
	}
	var taken []uuid.UUID
	var names []string
	for _, c := range pending {
		if state, _ := credentialState(reports, c.Version, e.username(CredentialName(c.Name))); state == CredentialReady {
			taken = append(taken, c.ID)
			names = append(names, SecretsOf(root.Name, CredentialName(c.Name)).all()...)
		}
	}
	if len(taken) == 0 {
		return nil
	}
	if err := q.ClearRestartPending(ctx, taken); err != nil {
		return fmt.Errorf("record the restarts of database %s: %w", root.ID, err)
	}
	receivers, err := d.secrets.Receivers(ctx, tx, identity.WorkspaceID(root.WorkspaceID), names)
	if err != nil {
		return err
	}
	releases := make([]uuid.UUID, len(receivers))
	for n, r := range receivers {
		releases[n] = r.Release
	}
	slices.SortFunc(releases, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	return d.execution.ReplaceContainersOfReleases(ctx, tx, slices.Compact(releases))
}

func (d *Databases) DeleteCredential(ctx context.Context, workspace identity.WorkspaceID, id ID, name CredentialName) error {
	return d.change(ctx, workspace, id, "delete a credential of", func(tx pgx.Tx, q *Queries, row LockDatabaseRow) error {
		if err := credentialsTaken(ctx, q, row.ID); err != nil {
			return err
		}
		c, err := namedCredential(ctx, q, row.ID, name)
		if err != nil {
			return err
		}
		if c.IsDefault {
			return ErrDefaultCredential
		}
		receivers, err := d.secrets.Receivers(ctx, tx, workspace, SecretsOf(row.Name, name).all())
		if err != nil {
			return err
		}
		if len(receivers) > 0 {
			r := receivers[0]
			return &apitypes.Error{Code: apitypes.Conflict, Message: fmt.Sprintf(
				"%s %s of app %s receives the secret %s; deploy it without the credential first", r.Use.Kind, r.Use.Workload, r.Use.App, r.Secret)}
		}
		if _, err := bumpCredentials(ctx, q, row.ID); err != nil {
			return err
		}
		if err := q.DeleteCredential(ctx, c.ID); err != nil {
			return fmt.Errorf("delete credential %s: %w", name, err)
		}
		return d.dropCredentialSecrets(ctx, tx, q, workspace, row.Name, name)
	})
}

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
		out.Credentials[n] = NodeCredential{ID: row.ID, Username: e.username(CredentialName(row.Name)), Access: Access(row.Access), Verifier: row.Verifier}
	}
	return out, nil
}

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
		switch _, err := namedCredential(ctx, q, row.ID, DefaultCredential); {
		case err == nil:
			return nil
		case !errors.Is(err, ErrCredentialNotFound):
			return err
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
		return d.project(ctx, tx, q, row)
	})
}
