package lazycloud

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/AmbientWare/lazycloud-go/internal/api"
	"github.com/AmbientWare/lazycloud-go/internal/manifest"
)

const (
	defaultDiskSize     = "50Gi"
	diskBlockBytes      = 4096
	minDiskBytes        = 1 << 30
	maxDiskBytes        = 1 << 40
	minDevboxDiskBytes  = 10 << 30
	defaultDatabaseSize = "small"
)

var resourceName = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

func (v Volume) volumeSpec() (api.VolumeMountSpec, error) {
	if v.Name == "" {
		return api.VolumeMountSpec{}, errors.New("a volume needs a Name")
	}
	if !path.IsAbs(v.Path()) {
		return api.VolumeMountSpec{}, fmt.Errorf("volume %s: MountPath must be absolute, not %q", v.Name, v.MountPath)
	}
	return api.VolumeMountSpec{
		Name:      v.Name,
		MountPath: new(v.Path()),
		ReadOnly:  &v.ReadOnly,
	}, nil
}

func (b CloudBucket) volumeSpec() (api.VolumeMountSpec, error) {
	if b.Name == "" || b.MountPath == "" || b.AccessKey == "" || b.SecretKey == "" {
		return api.VolumeMountSpec{}, fmt.Errorf("bucket %q needs a Name, a MountPath, and an AccessKey and SecretKey that name workspace secrets", b.Name)
	}
	if !path.IsAbs(b.MountPath) {
		return api.VolumeMountSpec{}, fmt.Errorf("bucket %s: MountPath must be absolute, not %q", b.Name, b.MountPath)
	}
	prefix := strings.TrimLeft(strings.TrimSpace(b.Prefix), "/")
	if slices.Contains(strings.Split(prefix, "/"), "..") {
		return api.VolumeMountSpec{}, fmt.Errorf("bucket %s: Prefix cannot leave the bucket with ..; name a path inside it", b.Name)
	}
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	return api.VolumeMountSpec{
		Name:      b.Name,
		MountPath: &b.MountPath,
		ReadOnly:  &b.ReadOnly,
		CloudBucket: &api.CloudBucketSpec{
			Bucket:          cmp.Or(b.Bucket, b.Name),
			Prefix:          &prefix,
			Region:          unlessZero(b.Region),
			Endpoint:        unlessZero(b.Endpoint),
			ForcePathStyle:  &b.ForcePathStyle,
			AccessKeySecret: b.AccessKey,
			SecretKeySecret: b.SecretKey,
		},
	}, nil
}

func (k Disk) mount() (api.DiskMountSpec, error) {
	mount := api.DiskMountSpec{Name: k.Name, MountPath: cmp.Or(k.MountPath, "/disks/"+k.Name)}
	if !resourceName.MatchString(k.Name) {
		return mount, fmt.Errorf("disk %q: a name is lowercase letters, digits and hyphens, and starts and ends with a letter or digit", k.Name)
	}
	if mount.MountPath == "/" {
		return mount, fmt.Errorf("disk %s: a devbox makes its own root disk; give this one another MountPath", k.Name)
	}
	if !path.IsAbs(mount.MountPath) || path.Clean(mount.MountPath) != mount.MountPath {
		return mount, fmt.Errorf("disk %s: MountPath must be absolute, without . or .. or a trailing slash", k.Name)
	}
	size, err := diskBytes(cmp.Or(k.Size, defaultDiskSize))
	if err != nil {
		return mount, fmt.Errorf("disk %s: %w", k.Name, err)
	}
	mount.SizeBytes = size
	return mount, nil
}

func diskBytes(text string) (int64, error) {
	mib, err := mebibytes(text)
	if err != nil {
		return 0, err
	}
	size := int64(mib) << 20
	if size < minDiskBytes || size > maxDiskBytes {
		return 0, fmt.Errorf("a disk holds from 1Gi to 1Ti, not %s", text)
	}
	return size, nil
}

func (d database[E]) use() databaseUse {
	var engine E
	use := databaseUse{request: api.CreateDatabaseRequest{
		Name: d.Name, Size: cmp.Or(d.Size, defaultDatabaseSize), Engine: new(engine.name()),
		HighAvailability: unlessZero(d.HighAvailability), Public: unlessZero(d.Public),
	}}
	switch {
	case !resourceName.MatchString(d.Name):
		use.err = fmt.Errorf("database %q: a name is lowercase letters, digits and hyphens, and starts and ends with a letter or digit", d.Name)
	case strings.HasSuffix(d.Name, "-ro"), strings.HasSuffix(d.Name, "-public"):
		use.err = fmt.Errorf("database %s: a name cannot end in -ro or -public, which name its other addresses", d.Name)
	case d.Disk != "":
		size, err := databaseDiskGiB(d.Disk)
		if err != nil {
			use.err = fmt.Errorf("database %s: Disk: %w", d.Name, err)
			return use
		}
		use.request.DiskGib = &size
	}
	return use
}

func databaseDiskGiB(text string) (int32, error) {
	size, err := mebibytes(text)
	if err != nil || size < 1<<10 || size>>10 > math.MaxInt32 || size%(1<<10) != 0 {
		return 0, fmt.Errorf("a database's disk is whole gibibytes such as 20Gi, not %q", text)
	}
	return int32(size >> 10), nil
}

func (p Postgres) databaseUse() databaseUse {
	use := p.use()
	use.request.Mode = new(api.Durable)
	return use
}

func (v Valkey) databaseUse() databaseUse {
	use := v.use()
	if !v.Cache {
		use.request.Mode = new(api.Durable)
		return use
	}
	use.request.Mode = new(api.Cache)
	if v.Disk != "" {
		use.err = fmt.Errorf("database %s: a cache has no disk; set Disk or Cache, not both", v.Name)
	}
	return use
}

type databaseSecret string

const (
	urlSecret      databaseSecret = "_URL"
	passwordSecret databaseSecret = "_PASSWORD"
	readURLSecret  databaseSecret = "_RO_URL"
)

func (u databaseUse) secretName(secret databaseSecret) string {
	stem := strings.ReplaceAll(u.request.Name, "-", "_")
	if u.credential != nil {
		stem += "__" + u.credential.Name
	}
	return "LAZYCLOUD_DB_" + strings.ToUpper(stem) + string(secret)
}

func (u databaseUse) secrets() []string {
	names := []string{u.secretName(urlSecret)}
	if u.credential == nil {
		names = append(names, u.secretName(passwordSecret))
	}
	if u.request.HighAvailability != nil {
		names = append(names, u.secretName(readURLSecret))
	}
	return names
}

// DatabaseCredential is a database credential a workload lists in Databases.
// The workload receives this credential's URL and not the default one's.
type DatabaseCredential struct {
	database databaseUse
	name     string
	access   Access
}

// Credential is a further credential of the database; ReadWrite when access is
// empty. Deploying a workload that lists it creates it when missing.
func (p Postgres) Credential(name string, access Access) DatabaseCredential {
	return DatabaseCredential{database: p.databaseUse(), name: name, access: access}
}

// Credential is a further credential of the database; ReadWrite when access is
// empty. Deploying a workload that lists it creates it when missing.
func (v Valkey) Credential(name string, access Access) DatabaseCredential {
	return DatabaseCredential{database: v.databaseUse(), name: name, access: access}
}

func (c DatabaseCredential) databaseUse() databaseUse {
	use := c.database
	access := api.DatabaseCredentialAccess(cmp.Or(c.access, ReadWrite))
	if use.err == nil && !access.Valid() {
		use.err = fmt.Errorf("database %s, credential %s: %q is not an access", use.request.Name, c.name, access)
	}
	use.credential = &api.CreateDatabaseCredentialRequest{Name: c.name, Access: &access}
	return use
}

func describeDatabases(uses []DatabaseUse) ([]manifest.Database, []string, error) {
	var databases []manifest.Database
	var secrets []string
	var problems []error
	for _, listed := range uses {
		use := listed.databaseUse()
		if use.err != nil {
			problems = append(problems, use.err)
			continue
		}
		secrets = append(secrets, use.secrets()...)
		request, err := json.Marshal(use.request)
		problems = append(problems, err)
		i := slices.IndexFunc(databases, func(d manifest.Database) bool { return string(d.Request) == string(request) })
		if i < 0 {
			i = len(databases)
			databases = append(databases, manifest.Database{Request: request})
		}
		if use.credential == nil {
			continue
		}
		credential, err := json.Marshal(use.credential)
		problems = append(problems, err)
		credentials := valueOr(databases[i].Credentials, nil)
		if !slices.ContainsFunc(credentials, func(other json.RawMessage) bool { return string(other) == string(credential) }) {
			credentials = append(credentials, credential)
		}
		databases[i].Credentials = &credentials
	}
	return databases, secrets, errors.Join(problems...)
}
