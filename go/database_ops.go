package lazycloud

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"os"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

const databasePoll = 2 * time.Second

// What the platform says about databases.
type (
	DatabaseInfo           = api.Database
	DatabaseOptions        = api.DatabaseOptions
	DatabaseBackup         = api.DatabaseBackup
	DatabaseDeletion       = api.DatabaseDeletion
	DatabaseCredentialInfo = api.DatabaseCredential
	CredentialRotation     = api.DatabaseCredentialRotation
)

// Databases yields the workspace's databases.
func Databases(ctx context.Context) iter.Seq2[DatabaseInfo, error] {
	return list(ctx, apiRequest{method: http.MethodGet, path: []string{"databases"}}, databasesOf)
}

func databasesOf(page api.DatabasePage) ([]DatabaseInfo, *string) {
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

// read is the value of one of the secrets a workload that lists the database
// gets.
func (u databaseUse) read(secret databaseSecret) (string, error) {
	if u.err != nil {
		return "", u.err
	}
	listing := "database " + u.request.Name
	if u.credential != nil {
		listing = fmt.Sprintf("credential %s of database %s", u.credential.Name, u.request.Name)
	}
	if secret == readURLSecret && u.request.HighAvailability == nil {
		return "", fmt.Errorf("%s has a read address only with HighAvailability", listing)
	}
	name := u.secretName(secret)
	value, listed := os.LookupEnv(name)
	if !listed {
		return "", &DatabaseNotListedError{Secret: name, Listing: listing}
	}
	return value, nil
}

// URL is the connection URL, in a workload that lists the database.
func (p Postgres) URL() (string, error) { return p.databaseUse().read(urlSecret) }

// Password is the password, in a workload that lists the database.
func (p Postgres) Password() (string, error) { return p.databaseUse().read(passwordSecret) }

// ReadURL is the URL of the standby that serves reads, in a workload that
// lists the database with HighAvailability.
func (p Postgres) ReadURL() (string, error) { return p.databaseUse().read(readURLSecret) }

// URLSecret names the secret, and environment variable, that holds the
// connection URL.
func (p Postgres) URLSecret() string { return p.databaseUse().secretName(urlSecret) }

// PasswordSecret names the secret, and environment variable, that holds the
// password.
func (p Postgres) PasswordSecret() string { return p.databaseUse().secretName(passwordSecret) }

// ReadURLSecret names the secret that holds the URL of the standby that serves
// reads. It exists with HighAvailability.
func (p Postgres) ReadURLSecret() string { return p.databaseUse().secretName(readURLSecret) }

// Manage is the database to create, change and look after.
func (p Postgres) Manage() ManagedDatabase { return ManagedDatabase{use: p.databaseUse()} }

// URL is the connection URL, in a workload that lists the database.
func (v Valkey) URL() (string, error) { return v.databaseUse().read(urlSecret) }

// Password is the password, in a workload that lists the database.
func (v Valkey) Password() (string, error) { return v.databaseUse().read(passwordSecret) }

// ReadURL is the URL of the standby that serves reads, in a workload that
// lists the database with HighAvailability.
func (v Valkey) ReadURL() (string, error) { return v.databaseUse().read(readURLSecret) }

// URLSecret names the secret, and environment variable, that holds the
// connection URL.
func (v Valkey) URLSecret() string { return v.databaseUse().secretName(urlSecret) }

// PasswordSecret names the secret, and environment variable, that holds the
// password.
func (v Valkey) PasswordSecret() string { return v.databaseUse().secretName(passwordSecret) }

// ReadURLSecret names the secret that holds the URL of the standby that serves
// reads. It exists with HighAvailability.
func (v Valkey) ReadURLSecret() string { return v.databaseUse().secretName(readURLSecret) }

// Manage is the database to create, change and look after.
func (v Valkey) Manage() ManagedDatabase { return ManagedDatabase{use: v.databaseUse()} }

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

// ManagedDatabase operates a Postgres or a Valkey of the workspace, found by
// its name.
type ManagedDatabase struct{ use databaseUse }

// Create makes the database, or returns the one that has its name.
func (d ManagedDatabase) Create(ctx context.Context) (DatabaseInfo, error) {
	c, err := connect(ctx)
	if err != nil {
		return DatabaseInfo{}, err
	}
	found, err := d.find(ctx, c)
	if _, missing := errors.AsType[*DatabaseNotFoundError](err); !missing {
		return found, err
	}
	return createDatabase(ctx, c, d.use.request)
}

// Restore makes the database from a backup; its name must be free.
func (d ManagedDatabase) Restore(ctx context.Context, backupID string) (DatabaseInfo, error) {
	if d.use.err != nil {
		return DatabaseInfo{}, d.use.err
	}
	c, err := connect(ctx)
	if err != nil {
		return DatabaseInfo{}, err
	}
	backup, err := fetch[DatabaseBackup](ctx, c, apiRequest{method: http.MethodGet, path: []string{"database-backups", backupID}})
	if err != nil {
		return DatabaseInfo{}, err
	}
	request := d.use.request
	if request.Engine != nil && *request.Engine != backup.Engine {
		return DatabaseInfo{}, fmt.Errorf("backup %s is a %s backup, not %s", backupID, backup.Engine, *request.Engine)
	}
	// The backup has the engine and mode; the platform refuses both with it.
	request.Engine, request.Mode, request.RestoreFrom = nil, nil, &backup.ID
	return createDatabase(ctx, c, request)
}

func createDatabase(ctx context.Context, c platform, request api.CreateDatabaseRequest) (DatabaseInfo, error) {
	options, err := fetch[DatabaseOptions](ctx, c, apiRequest{method: http.MethodGet, path: []string{"databases", "options"}})
	if err != nil {
		return DatabaseInfo{}, err
	}
	if !options.Available {
		unavailable := &DatabaseUnavailableError{Message: cmp.Or(text(options.UnavailableMessage), "this workspace cannot create databases")}
		if options.UnavailableReason != nil {
			unavailable.Reason = string(*options.UnavailableReason)
		}
		return DatabaseInfo{}, unavailable
	}
	return fetch[DatabaseInfo](ctx, c, apiRequest{method: http.MethodPost, path: []string{"databases"}, body: request})
}

func (d ManagedDatabase) find(ctx context.Context, c platform) (DatabaseInfo, error) {
	name := d.use.request.Name
	if d.use.err != nil {
		return DatabaseInfo{}, d.use.err
	}
	page, err := fetch[api.DatabasePage](ctx, c, apiRequest{method: http.MethodGet, path: []string{"databases"}, query: query("name", name)})
	if err != nil {
		return DatabaseInfo{}, err
	}
	n := slices.IndexFunc(page.Databases, func(found DatabaseInfo) bool { return found.Name == name })
	if n < 0 {
		return DatabaseInfo{}, &DatabaseNotFoundError{Name: name}
	}
	found := page.Databases[n]
	if engine := d.use.request.Engine; engine != nil && *engine != found.Engine {
		return DatabaseInfo{}, fmt.Errorf("database %s runs %s, not %s", name, found.Engine, *engine)
	}
	return found, nil
}

// act makes one operation on the database, which it finds first.
func act[T any](ctx context.Context, d ManagedDatabase, r apiRequest) (T, error) {
	var none T
	c, err := connect(ctx)
	if err != nil {
		return none, err
	}
	found, err := d.find(ctx, c)
	if err != nil {
		return none, err
	}
	r.path = append([]string{"databases", found.ID.String()}, r.path...)
	return fetch[T](ctx, c, r)
}

// Get is the database as it is now.
func (d ManagedDatabase) Get(ctx context.Context) (DatabaseInfo, error) {
	c, err := connect(ctx)
	if err != nil {
		return DatabaseInfo{}, err
	}
	return d.find(ctx, c)
}

// Wait returns the database once it serves. The error is a
// DatabaseNotReadyError when it fails or stops instead.
func (d ManagedDatabase) Wait(ctx context.Context) (DatabaseInfo, error) {
	c, err := connect(ctx)
	if err != nil {
		return DatabaseInfo{}, err
	}
	found, err := d.find(ctx, c)
	for err == nil {
		switch found.Status.Phase {
		case api.DatabasePhaseReady:
			return found, nil
		case api.DatabasePhaseFailed, api.DatabasePhaseStopping, api.DatabasePhaseStopped:
			return found, &DatabaseNotReadyError{Database: found}
		case api.DatabasePhaseCreating, api.DatabasePhaseStarting:
		}
		if err = pause(ctx, databasePoll); err != nil {
			break
		}
		found, err = retry(ctx, c.reads(), func() (DatabaseInfo, error) {
			return fetch[DatabaseInfo](ctx, c, apiRequest{method: http.MethodGet, path: []string{"databases", found.ID.String()}})
		})
	}
	return found, err
}

// Start runs a stopped database again.
func (d ManagedDatabase) Start(ctx context.Context) (DatabaseInfo, error) {
	return act[DatabaseInfo](ctx, d, apiRequest{method: http.MethodPost, path: []string{"start"}})
}

// Stop ends the engine and keeps the database, its disk and its backups.
func (d ManagedDatabase) Stop(ctx context.Context) (DatabaseInfo, error) {
	return act[DatabaseInfo](ctx, d, apiRequest{method: http.MethodPost, path: []string{"stop"}})
}

// DatabaseChange is what Update changes; what is nil stays as it is.
type DatabaseChange struct {
	// Size moves the database to another size, which restarts its engine.
	Size *string
	// DiskGiB grows the disk while the database runs; it never shrinks.
	DiskGiB *int32
	// AutoGrowGiB lets the disk grow by itself as it fills, up to this size.
	// Zero stops that.
	AutoGrowGiB      *int32
	HighAvailability *bool
	Public           *bool
}

// Update changes a running database.
func (d ManagedDatabase) Update(ctx context.Context, change DatabaseChange) (DatabaseInfo, error) {
	request := api.UpdateDatabaseRequest{
		Size: change.Size, VolumeGib: change.DiskGiB, HighAvailability: change.HighAvailability, Public: change.Public,
	}
	if limit := change.AutoGrowGiB; limit != nil {
		request.VolumeAutoGrow = new(*limit > 0)
		if *limit > 0 {
			request.VolumeAutoGrowLimitGib = limit
		}
	}
	return act[DatabaseInfo](ctx, d, apiRequest{method: http.MethodPatch, body: request})
}

// Delete removes the database, its secrets and its disk. A durable one is
// backed up first; without finalBackup its earlier backups go too.
func (d ManagedDatabase) Delete(ctx context.Context, finalBackup bool) (DatabaseDeletion, error) {
	return act[DatabaseDeletion](ctx, d, apiRequest{
		method: http.MethodDelete, query: query("final_backup", strconv.FormatBool(finalBackup)),
	})
}

// Backup starts a backup, which replaces the earlier one once it is ready.
func (d ManagedDatabase) Backup(ctx context.Context) (DatabaseBackup, error) {
	return act[DatabaseBackup](ctx, d, apiRequest{method: http.MethodPost, path: []string{"backups"}})
}

// Backups yields the database's backups, newest first.
func (d ManagedDatabase) Backups(ctx context.Context) iter.Seq2[DatabaseBackup, error] {
	return func(yield func(DatabaseBackup, error) bool) {
		found, err := d.Get(ctx)
		if err != nil {
			yield(DatabaseBackup{}, err)
			return
		}
		list(ctx, apiRequest{
			method: http.MethodGet, path: []string{"database-backups"}, query: query("database_id", found.ID.String()),
		}, func(page api.DatabaseBackupPage) ([]DatabaseBackup, *string) { return page.Backups, page.NextCursor })(yield)
	}
}

// Logs yields what the engine wrote.
func (d ManagedDatabase) Logs(ctx context.Context, q LogQuery) iter.Seq2[LogEntry, error] {
	return func(yield func(LogEntry, error) bool) {
		c, err := connect(ctx)
		if err != nil {
			yield(LogEntry{}, err)
			return
		}
		found, err := d.find(ctx, c)
		if err != nil {
			yield(LogEntry{}, err)
			return
		}
		c.logs(ctx, q, "databases", found.ID.String(), "logs")(yield)
	}
}

// Credentials yields the database's credentials, the default one first.
func (d ManagedDatabase) Credentials(ctx context.Context) iter.Seq2[DatabaseCredentialInfo, error] {
	return func(yield func(DatabaseCredentialInfo, error) bool) {
		found, err := d.Get(ctx)
		if err != nil {
			yield(DatabaseCredentialInfo{}, err)
			return
		}
		credentialsOf(ctx, found.ID)(yield)
	}
}

func credentialsOf(ctx context.Context, database uuid.UUID) iter.Seq2[DatabaseCredentialInfo, error] {
	return list(ctx, apiRequest{method: http.MethodGet, path: []string{"databases", database.String(), "credentials"}},
		func(page api.DatabaseCredentialPage) ([]DatabaseCredentialInfo, *string) {
			return page.Credentials, page.NextCursor
		})
}

// CreateCredential adds a user with a password of its own; ReadWrite when
// access is empty.
func (d ManagedDatabase) CreateCredential(ctx context.Context, name string, access Access) (DatabaseCredentialInfo, error) {
	request := api.CreateDatabaseCredentialRequest{Name: name, Access: new(api.DatabaseCredentialAccess(cmp.Or(access, ReadWrite)))}
	return act[DatabaseCredentialInfo](ctx, d, apiRequest{method: http.MethodPost, path: []string{"credentials"}, body: request})
}

// RotateCredential gives a credential a new password; the default one when
// name is empty. Open sessions stay, and the workloads that use it restart.
func (d ManagedDatabase) RotateCredential(ctx context.Context, name string) (CredentialRotation, error) {
	return act[CredentialRotation](ctx, d, apiRequest{
		method: http.MethodPost, path: []string{"credentials", cmp.Or(name, "default"), "rotate"},
	})
}

// DeleteCredential removes a credential and ends its sessions. The platform
// refuses while a deployed workload uses it.
func (d ManagedDatabase) DeleteCredential(ctx context.Context, name string) error {
	c, err := connect(ctx)
	if err != nil {
		return err
	}
	found, err := d.find(ctx, c)
	if err != nil {
		return err
	}
	return c.tell(ctx, apiRequest{method: http.MethodDelete, path: []string{"databases", found.ID.String(), "credentials", name}})
}

// ensureDatabases creates the databases and credentials the workspace lacks,
// and refuses ones that are not what the workload declares.
func ensureDatabases(ctx context.Context, uses []DatabaseUse) error {
	for _, listed := range uses {
		use := listed.databaseUse()
		database := ManagedDatabase{use: use}
		found, err := database.Create(ctx)
		if err != nil {
			return err
		}
		if use.request.HighAvailability != nil && *use.request.HighAvailability && !found.HighAvailability {
			return fmt.Errorf("database %s has no high availability, and this workload reads its standby; turn it on with Manage().Update", found.Name)
		}
		if use.credential == nil {
			continue
		}
		if err := ensureCredential(ctx, database, found, *use.credential); err != nil {
			return err
		}
	}
	return nil
}

func ensureCredential(ctx context.Context, database ManagedDatabase, found DatabaseInfo, wanted api.CreateDatabaseCredentialRequest) error {
	access := ReadWrite
	if wanted.Access != nil {
		access = Access(*wanted.Access)
	}
	for credential, err := range credentialsOf(ctx, found.ID) {
		if err != nil {
			return err
		}
		if credential.Name != wanted.Name {
			continue
		}
		if Access(credential.Access) != access {
			return fmt.Errorf("credential %s of database %s has %s access, not %s; delete it to create it again", wanted.Name, found.Name, credential.Access, access)
		}
		return nil
	}
	_, err := database.CreateCredential(ctx, wanted.Name, access)
	return err
}
