package lazycloud

import (
	"path/filepath"
	"strings"

	"github.com/AmbientWare/lazycloud-go/internal/api"
	"github.com/AmbientWare/lazycloud-go/internal/manifest"
)

// This file stands in for what the runner's branch defines. Delete it at the
// merge.

func (s *Sandbox) workloadSpec() (api.WorkloadSpec, error) {
	return api.WorkloadSpec{Kind: api.WorkloadKindSandbox, Name: s.name}, nil
}

func (p *Pod) workloadSpec() (api.WorkloadSpec, error) {
	return api.WorkloadSpec{Kind: api.WorkloadKindPod, Name: p.name}, nil
}

func (i *Image) definition() (api.ImageDefinition, error) { //nolint:unparam // The real one reads files.
	return api.ImageDefinition{BaseImage: &i.Base}, nil
}

func (i *Image) context() (*manifest.ImageContext, error) {
	if i.ContextDir == "" {
		return nil, nil //nolint:nilnil // No directory is no context.
	}
	directory, err := filepath.Abs(i.ContextDir)
	return &manifest.ImageContext{Directory: directory, Include: &i.Include}, err //nolint:wrapcheck // The real one names what failed.
}

func (p Postgres) databaseUse() databaseUse {
	return stubDatabase(api.Postgres, p.Name, p.Size, p.HighAvailability)
}

func (v Valkey) databaseUse() databaseUse {
	return stubDatabase(api.Valkey, v.Name, v.Size, v.HighAvailability)
}

func stubDatabase(engine api.DatabaseEngine, name, size string, standby bool) databaseUse {
	stem := "LAZYCLOUD_DB_" + strings.ToUpper(name)
	use := databaseUse{
		request: api.CreateDatabaseRequest{Name: name, Size: size, Engine: &engine},
		secrets: []string{stem + "_URL", stem + "_PASSWORD"},
	}
	if standby {
		use.request.HighAvailability = &standby
		use.secrets = append(use.secrets, stem+"_RO_URL")
	}
	return use
}

// DatabaseCredential is a database credential a workload lists in Databases.
type DatabaseCredential struct {
	database databaseUse
	name     string
	access   Access
}

// Credential is a further credential of the database.
func (p Postgres) Credential(name string, access Access) DatabaseCredential {
	return DatabaseCredential{database: p.databaseUse(), name: name, access: access}
}

// Credential is a further credential of the database.
func (v Valkey) Credential(name string, access Access) DatabaseCredential {
	return DatabaseCredential{database: v.databaseUse(), name: name, access: access}
}

func (c DatabaseCredential) databaseUse() databaseUse {
	use := c.database
	access := api.DatabaseCredentialAccess(c.access)
	use.credential = &api.CreateDatabaseCredentialRequest{Name: c.name, Access: &access}
	stem := "LAZYCLOUD_DB_" + strings.ToUpper(use.request.Name+"__"+c.name)
	use.secrets = []string{stem + "_URL"}
	if use.request.HighAvailability != nil {
		use.secrets = append(use.secrets, stem+"_RO_URL")
	}
	return use
}
