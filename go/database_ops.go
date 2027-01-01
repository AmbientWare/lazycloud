package lazycloud

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"iter"
	"math"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

const databasePoll = 2 * time.Second

// Databases yields the workspace's databases.
func Databases(ctx context.Context) iter.Seq2[DatabaseInfo, error] {
	return list(ctx, apiRequest{method: http.MethodGet, path: []string{"databases"}}, databasesOf)
}

func databasesOf(page databasePage) ([]DatabaseInfo, *string) {
	return page.Databases, page.NextCursor
}

// GetDatabaseOptions says whether the workspace can have databases, and of
// which sizes.
func GetDatabaseOptions(ctx context.Context) (DatabaseOptions, error) {
	return ask[DatabaseOptions](ctx, apiRequest{method: http.MethodGet, path: []string{"databases", "options"}})
}

// DeleteDatabaseBackup removes a backup. The platform refuses while a
// database is being restored from it.
func DeleteDatabaseBackup(ctx context.Context, id string) error {
	return tell(ctx, apiRequest{method: http.MethodDelete, path: []string{"database-backups", id}})
}

func (u databaseUse) read(secret databaseSecret) (string, error) {
	if u.err != nil {
		return "", u.err
	}
	listing := "database " + u.request.Name
	if u.credential != nil {
		listing = fmt.Sprintf("credential %s of database %s", u.credential.Name, u.request.Name)
	}
	if secret == readURLSecret && u.request.HighAvailability == nil {
		listing += ", declared with HighAvailability,"
	}
	name := u.secretName(secret)
	value, listed := os.LookupEnv(name)
	if !listed {
		return "", &DatabaseNotListedError{Secret: name, Listing: listing}
	}
	return value, nil
}

// URL is the connection URL, in a workload that lists the database.
func (d database[E]) URL() (string, error) { return d.use().read(urlSecret) }

// Password is the password, in a workload that lists the database.
func (d database[E]) Password() (string, error) { return d.use().read(passwordSecret) }

// ReadURL is the URL of the standby that serves reads, in a workload that
// lists the database with HighAvailability.
func (d database[E]) ReadURL() (string, error) { return d.use().read(readURLSecret) }

// URLSecret names the secret, and environment variable, that holds the
// connection URL.
func (d database[E]) URLSecret() string { return d.use().secretName(urlSecret) }

// PasswordSecret names the secret, and environment variable, that holds the
// password.
func (d database[E]) PasswordSecret() string { return d.use().secretName(passwordSecret) }

// ReadURLSecret names the secret that holds the URL of the standby that serves
// reads. It exists with HighAvailability.
func (d database[E]) ReadURLSecret() string { return d.use().secretName(readURLSecret) }

// URL is this credential's URL, in a workload that lists it.
func (c DatabaseCredential) URL() (string, error) { return c.databaseUse().read(urlSecret) }

// ReadURL is this credential's URL of the standby that serves reads, in a
// workload that lists it on a database with HighAvailability.
func (c DatabaseCredential) ReadURL() (string, error) { return c.databaseUse().read(readURLSecret) }

// URLSecret names the secret, and environment variable, that holds this
// credential's URL.
func (c DatabaseCredential) URLSecret() string { return c.databaseUse().secretName(urlSecret) }

// ReadURLSecret names the secret that holds this credential's URL of the
// standby that serves reads. It exists with HighAvailability.
func (c DatabaseCredential) ReadURLSecret() string {
	return c.databaseUse().secretName(readURLSecret)
}

// Create makes the database, or returns the one that has its name.
func (p Postgres) Create(ctx context.Context) (DatabaseInfo, error) {
	return p.databaseUse().create(ctx)
}

// Create makes the database, or returns the one that has its name.
func (v Valkey) Create(ctx context.Context) (DatabaseInfo, error) {
	return v.databaseUse().create(ctx)
}

// Restore makes the database from a backup; its name must be free.
func (p Postgres) Restore(ctx context.Context, backupID string) (DatabaseInfo, error) {
	return p.databaseUse().restore(ctx, backupID)
}

// Restore makes the database from a backup; its name must be free.
func (v Valkey) Restore(ctx context.Context, backupID string) (DatabaseInfo, error) {
	return v.databaseUse().restore(ctx, backupID)
}

func (u databaseUse) create(ctx context.Context) (DatabaseInfo, error) {
	c, found, err := u.locate(ctx)
	if _, missing := errors.AsType[*DatabaseNotFoundError](err); !missing {
		return found, err
	}
	return createDatabase(ctx, c, u.request)
}

func (u databaseUse) restore(ctx context.Context, backupID string) (DatabaseInfo, error) {
	if u.err != nil {
		return DatabaseInfo{}, u.err
	}
	c, err := connect(ctx)
	if err != nil {
		return DatabaseInfo{}, err
	}
	backup, err := fetch[DatabaseBackup](ctx, c, apiRequest{method: http.MethodGet, path: []string{"database-backups", backupID}})
	if err != nil {
		return DatabaseInfo{}, err
	}
	request := u.request
	if request.Engine != nil && string(*request.Engine) != string(backup.Engine) {
		return DatabaseInfo{}, &ConfigurationError{Message: fmt.Sprintf("backup %s is a %s backup, not %s", backupID, backup.Engine, *request.Engine)}
	}
	request.Engine, request.Mode, request.RestoreFrom = nil, nil, &backup.ID
	return createDatabase(ctx, c, request)
}

func createDatabase(ctx context.Context, c platform, request api.CreateDatabaseRequest) (DatabaseInfo, error) {
	options, err := fetch[DatabaseOptions](ctx, c, apiRequest{method: http.MethodGet, path: []string{"databases", "options"}})
	if err != nil {
		return DatabaseInfo{}, err
	}
	if !options.Available {
		unavailable := &DatabaseUnavailableError{Message: cmp.Or(valueOr(options.UnavailableMessage, ""), "this workspace cannot create databases")}
		if options.UnavailableReason != nil {
			unavailable.Reason = *options.UnavailableReason
		}
		return DatabaseInfo{}, unavailable
	}
	return fetch[DatabaseInfo](ctx, c, apiRequest{method: http.MethodPost, path: []string{"databases"}, body: request})
}

func (u databaseUse) find(ctx context.Context, c platform) (DatabaseInfo, error) {
	name := u.request.Name
	if u.err != nil {
		return DatabaseInfo{}, u.err
	}
	page, err := fetch[databasePage](ctx, c, apiRequest{method: http.MethodGet, path: []string{"databases"}, query: query("name", name)})
	if err != nil {
		return DatabaseInfo{}, err
	}
	n := slices.IndexFunc(page.Databases, func(found DatabaseInfo) bool { return found.Name == name })
	if n < 0 {
		return DatabaseInfo{}, &DatabaseNotFoundError{Name: name}
	}
	found := page.Databases[n]
	if engine := u.request.Engine; engine != nil && string(*engine) != string(found.Engine) {
		return DatabaseInfo{}, &ConfigurationError{Message: fmt.Sprintf("database %s runs %s, not %s", name, found.Engine, *engine)}
	}
	return found, nil
}

func (u databaseUse) locate(ctx context.Context) (platform, DatabaseInfo, error) {
	c, err := connect(ctx)
	if err != nil {
		return c, DatabaseInfo{}, err
	}
	found, err := u.find(ctx, c)
	return c, found, err
}

func act[T any](ctx context.Context, u databaseUse, r apiRequest) (T, error) {
	c, found, err := u.locate(ctx)
	if err != nil {
		var none T
		return none, err
	}
	r.path = append([]string{"databases", found.ID}, r.path...)
	return fetch[T](ctx, c, r)
}

// Info is the database as it is now.
func (d database[E]) Info(ctx context.Context) (DatabaseInfo, error) {
	_, found, err := d.use().locate(ctx)
	return found, err
}

// Wait returns the database once it serves. The error is a
// DatabaseNotReadyError when it fails or stops instead. After an upgrade that
// went back it serves the version it had and UpgradeFailure is set.
func (d database[E]) Wait(ctx context.Context) (DatabaseInfo, error) {
	c, found, err := d.use().locate(ctx)
	if err != nil && ctx.Err() != nil {
		return found, fmt.Errorf("find database %s: %w", d.Name, err)
	}
	for err == nil {
		switch found.Status.Phase {
		case DatabaseReady:
			return found, nil
		case DatabaseFailed, DatabaseStopping, DatabaseStopped:
			return found, &DatabaseNotReadyError{Database: found}
		case DatabaseCreating, DatabaseStarting:
		}
		if err := pause(ctx, databasePoll); err != nil {
			return found, stillWaiting(found, err)
		}
		var next DatabaseInfo
		next, err = retry(ctx, c.reads(), func() (DatabaseInfo, error) {
			return fetch[DatabaseInfo](ctx, c, apiRequest{method: http.MethodGet, path: []string{"databases", found.ID}})
		})
		if err != nil && ctx.Err() != nil {
			return found, stillWaiting(found, err)
		}
		found = next
	}
	return found, err
}

func stillWaiting(database DatabaseInfo, err error) error {
	state := string(database.Status.Phase)
	if reason := database.Status.Reason; reason != nil {
		state += " (" + strings.ReplaceAll(string(*reason), "_", " ") + ")"
	}
	return fmt.Errorf("wait for database %s to be ready: it is still %s: %w", database.Name, state, err)
}

// Start runs a stopped database again.
func (d database[E]) Start(ctx context.Context) (DatabaseInfo, error) {
	return act[DatabaseInfo](ctx, d.use(), apiRequest{method: http.MethodPost, path: []string{"start"}})
}

// Stop ends the engine and keeps the database, its disk and its backups.
func (d database[E]) Stop(ctx context.Context) (DatabaseInfo, error) {
	return act[DatabaseInfo](ctx, d.use(), apiRequest{method: http.MethodPost, path: []string{"stop"}})
}

// DatabaseChange is what Update changes; what is nil stays as it is.
type DatabaseChange struct {
	// Size moves the database to another size, which restarts its engine.
	Size *string
	// Disk grows the disk, to a size such as "30Gi", while the database runs;
	// it never shrinks.
	Disk *string
	// DiskLimit lets the disk grow by itself as it fills, up to this size.
	// An empty one stops that.
	DiskLimit        *string
	HighAvailability *bool
	Public           *bool
	// MajorVersion upgrades the engine, on its own. The database stops, a
	// backup is taken and its data is converted, then it starts; a cache
	// starts empty. The addresses and passwords stay. After a failure
	// DatabaseInfo.UpgradeFailure says why and what to do, and the database
	// serves the version it had or, when the new version does not start, is
	// stopped.
	MajorVersion *int
}

// Update changes a running database.
func (d database[E]) Update(ctx context.Context, change DatabaseChange) (DatabaseInfo, error) {
	if change == (DatabaseChange{}) {
		return DatabaseInfo{}, errors.New("a DatabaseChange sets at least one field")
	}
	request := api.UpdateDatabaseRequest{
		Size: change.Size, HighAvailability: change.HighAvailability, Public: change.Public,
	}
	if version := change.MajorVersion; version != nil {
		if *version < 1 || *version > math.MaxInt32 {
			return DatabaseInfo{}, fmt.Errorf("%d is not a major version of an engine", *version)
		}
		request.MajorVersion = new(int32(*version))
	}
	if change.Disk != nil {
		size, err := databaseDiskGiB(*change.Disk)
		if err != nil {
			return DatabaseInfo{}, fmt.Errorf("DatabaseChange.Disk: %w", err)
		}
		request.DiskGib = &size
	}
	if change.DiskLimit != nil {
		request.DiskAutoGrow = new(*change.DiskLimit != "")
	}
	if limit := valueOr(change.DiskLimit, ""); limit != "" {
		size, err := databaseDiskGiB(limit)
		if err != nil {
			return DatabaseInfo{}, fmt.Errorf("DatabaseChange.DiskLimit: %w", err)
		}
		request.DiskAutoGrowLimitGib = &size
	}
	return act[DatabaseInfo](ctx, d.use(), apiRequest{method: http.MethodPatch, body: request})
}

// Delete removes the database, its secrets and its disk. A durable one is
// backed up first; without finalBackup its earlier backups go too.
func (d database[E]) Delete(ctx context.Context, finalBackup bool) (DatabaseDeletion, error) {
	return act[DatabaseDeletion](ctx, d.use(), apiRequest{
		method: http.MethodDelete, query: query("final_backup", strconv.FormatBool(finalBackup)),
	})
}

// Backup starts a backup, which replaces the earlier one once it is ready.
func (d database[E]) Backup(ctx context.Context) (DatabaseBackup, error) {
	return act[DatabaseBackup](ctx, d.use(), apiRequest{method: http.MethodPost, path: []string{"backups"}})
}

// Backups yields the database's backups, newest first.
func (d database[E]) Backups(ctx context.Context) iter.Seq2[DatabaseBackup, error] {
	return func(yield func(DatabaseBackup, error) bool) {
		found, err := d.Info(ctx)
		if err != nil {
			yield(DatabaseBackup{}, err)
			return
		}
		list(ctx, apiRequest{
			method: http.MethodGet, path: []string{"database-backups"}, query: query("database_id", found.ID),
		}, func(page databaseBackupPage) ([]DatabaseBackup, *string) { return page.Backups, page.NextCursor })(yield)
	}
}

// Logs yields what the engine wrote.
func (d database[E]) Logs(ctx context.Context, q LogQuery) iter.Seq2[LogEntry, error] {
	return func(yield func(LogEntry, error) bool) {
		c, found, err := d.use().locate(ctx)
		if err != nil {
			yield(LogEntry{}, err)
			return
		}
		c.logs(ctx, q, "databases", found.ID, "logs")(yield)
	}
}

// Credentials yields the database's credentials, the default one first.
func (d database[E]) Credentials(ctx context.Context) iter.Seq2[DatabaseCredentialInfo, error] {
	return func(yield func(DatabaseCredentialInfo, error) bool) {
		found, err := d.Info(ctx)
		if err != nil {
			yield(DatabaseCredentialInfo{}, err)
			return
		}
		credentialsOf(ctx, found.ID)(yield)
	}
}

func credentialsOf(ctx context.Context, database string) iter.Seq2[DatabaseCredentialInfo, error] {
	return list(ctx, apiRequest{method: http.MethodGet, path: []string{"databases", database, "credentials"}},
		func(page databaseCredentialPage) ([]DatabaseCredentialInfo, *string) {
			return page.Credentials, page.NextCursor
		})
}

// CreateCredential adds a user with a password of its own; ReadWrite when
// access is empty.
func (d database[E]) CreateCredential(ctx context.Context, name string, access Access) (DatabaseCredentialInfo, error) {
	return d.use().createCredential(ctx, name, access)
}

func (u databaseUse) createCredential(ctx context.Context, name string, access Access) (DatabaseCredentialInfo, error) {
	request := api.CreateDatabaseCredentialRequest{Name: name, Access: new(api.DatabaseCredentialAccess(cmp.Or(access, ReadWrite)))}
	return act[DatabaseCredentialInfo](ctx, u, apiRequest{method: http.MethodPost, path: []string{"credentials"}, body: request})
}

// RotateCredential gives a credential a new password; the default one when
// name is empty. Open sessions stay, and the workloads that use it restart.
func (d database[E]) RotateCredential(ctx context.Context, name string) (CredentialRotation, error) {
	return act[CredentialRotation](ctx, d.use(), apiRequest{
		method: http.MethodPost, path: []string{"credentials", cmp.Or(name, "default"), "rotate"},
	})
}

// DeleteCredential removes a credential and ends its sessions. The platform
// refuses while a deployed workload uses it.
func (d database[E]) DeleteCredential(ctx context.Context, name string) error {
	c, found, err := d.use().locate(ctx)
	if err != nil {
		return err
	}
	return c.tell(ctx, apiRequest{method: http.MethodDelete, path: []string{"databases", found.ID, "credentials", name}})
}

func ensureDatabases(ctx context.Context, uses []DatabaseUse) error {
	for _, listed := range uses {
		use := listed.databaseUse()
		found, err := use.create(ctx)
		if err != nil {
			return err
		}
		if use.request.HighAvailability != nil && *use.request.HighAvailability && !found.HighAvailability {
			return &ConfigurationError{Message: fmt.Sprintf("database %s has no high availability, and this workload reads its standby; turn it on with Update", found.Name)}
		}
		if use.credential == nil {
			continue
		}
		if err := ensureCredential(ctx, use, found); err != nil {
			return err
		}
	}
	return nil
}

func ensureCredential(ctx context.Context, use databaseUse, found DatabaseInfo) error {
	wanted := *use.credential
	access := Access(*wanted.Access)
	for credential, err := range credentialsOf(ctx, found.ID) {
		if err != nil {
			return err
		}
		if credential.Name != wanted.Name {
			continue
		}
		if credential.Access != access {
			return &ConfigurationError{Message: fmt.Sprintf("credential %s of database %s has %s access, not %s; delete it to create it again", wanted.Name, found.Name, credential.Access, access)}
		}
		return nil
	}
	_, err := use.createCredential(ctx, wanted.Name, access)
	return err
}
