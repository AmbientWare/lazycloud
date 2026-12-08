package databases

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/control"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/platformimages"
	"github.com/AmbientWare/lazycloud/internal/secrets"
)

const (
	postgresPort = 5432
	valkeyPort   = 6379

	// A durable Valkey rewrites its append-only file from a forked child,
	// and every page written meanwhile is copied, so half the container's
	// memory stays free for the copy, the rewrite buffer and client buffers.
	// A cache never forks and keeps a quarter free for fragmentation and
	// client buffers.
	valkeyDurableMemoryPercent = 50
	valkeyCacheMemoryPercent   = 75

	passwordSuffix = "_PASSWORD"

	postgresAccepted = "/tmp/lazycloud-postgres-accepted"

	// VolumeMount is where the host mounts a durable database's volume in
	// its container; the agent makes the data directory under it.
	VolumeMount = "/var/lib/lazycloud/database"
)

var secretVariable = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Clients reach the engine through the supervisor's tunnel, so every
// connection arrives from loopback: no line of pg_hba.conf may trust it.
// The database's superuser can write any file its engine owns, so
// pg_hba.conf and pg_ident.conf live outside the volume in a directory root
// owns, and they and the listen address are given on the command line,
// which ALTER SYSTEM and postgresql.conf cannot override.
// The image's /dev/shm is 64 MiB, less than parallel queries need, so
// dynamic shared memory comes from System V segments. initdb runs in a
// directory beside the data directory and is renamed into place, so a host
// lost during it leaves an empty data directory and the next start
// initialises again. The password is set on every start because a restored
// volume carries the password of the database it was backed up from. A role
// or database setting outranks the command line and single-user mode exits
// 0 after an error, so that run's output is captured, searched for errors
// and never printed without the password removed. That run also does any
// crash recovery, after which the engine itself starts from a clean
// shutdown, so its recovery lines are printed or the log would never show
// one.
const postgresStart = `set -euo pipefail
mount=@MOUNT@
data=$mount/data
init=$mount/init
password="${@PASSWORD@:?the database password is not set}"

fail() {
	echo "lazycloud: $1" >&2
	exit 78
}

[ ! -L "$data" ] || fail "the data directory is a symbolic link"
if [ ! -s "$data/PG_VERSION" ]; then
	rm -rf "$init"
	install -d -m 0700 -o postgres -g postgres "$init"
	pwfile=$(mktemp)
	printf '%s\n' "$password" > "$pwfile"
	chown postgres "$pwfile"
	gosu postgres initdb -D "$init" --username=postgres --pwfile="$pwfile" --auth=scram-sha-256 \
		--data-checksums --encoding=UTF8 --locale=C.UTF-8 > /dev/null
	rm -f "$pwfile"
	mv -T "$init" "$data"
	sync -f "$data"
fi
if [ "$(stat -c %U:%G "$data")" != postgres:postgres ]; then
	chown -hR postgres:postgres "$data"
fi
chmod 0700 "$data"

conf=$(mktemp -d)
cat > "$conf/pg_hba.conf" <<'HBA'
local all all scram-sha-256
host all all 127.0.0.1/32 scram-sha-256
host all all ::1/128 scram-sha-256
HBA
: > "$conf/pg_ident.conf"
chmod 0755 "$conf"
chmod 0644 "$conf/pg_hba.conf" "$conf/pg_ident.conf"

set +e
out=$(printf "ALTER ROLE postgres PASSWORD '%s';\n" "$password" | gosu postgres postgres --single -D "$data" \
	-c password_encryption=scram-sha-256 -c log_statement=none -c log_min_duration_statement=-1 \
	-c log_min_duration_sample=-1 -c log_min_error_statement=panic -c logging_collector=off -c log_destination=stderr \
	-c debug_print_parse=off -c debug_print_rewritten=off -c debug_print_plan=off \
	-c shared_preload_libraries= -c session_preload_libraries= -c local_preload_libraries= postgres 2>&1)
status=$?
set -e
if [ "$status" -ne 0 ] || printf '%s\n' "$out" | grep -Eq '(ERROR|FATAL|PANIC):'; then
	printf '%s\n' "$out" | grep -E '(ERROR|FATAL|PANIC):' | sed "s/$password/[password]/g" >&2 || true
	fail "the database password could not be set"
fi
if printf '%s\n' "$out" | grep -q 'automatic recovery in progress'; then
	printf '%s\n' "$out" | sed -e 's/^\(backend> \)*//' -e "s/$password/[password]/g" | grep -F ' LOG:  ' >&2 || true
fi
unset out

limit=$(cat /sys/fs/cgroup/memory.max 2> /dev/null || echo max)
if [ "$limit" = max ]; then
	limit=$(( $(awk '/^MemTotal:/ { print $2 }' /proc/meminfo) * 1024 ))
fi
mb=$(( limit / 1048576 ))
maintenance=$(( mb / 16 ))
if [ "$maintenance" -gt 2048 ]; then maintenance=2048; fi
work=$(( mb / 800 ))
if [ "$work" -lt 4 ]; then work=4; fi

exec gosu postgres postgres -D "$data" \
	-c hba_file="$conf/pg_hba.conf" -c ident_file="$conf/pg_ident.conf" \
	-c listen_addresses=127.0.0.1 -c port=@PORT@ -c unix_socket_directories= \
	-c password_encryption=scram-sha-256 -c dynamic_shared_memory_type=sysv \
	-c max_connections=200 -c shared_buffers="$(( mb / 4 ))MB" -c effective_cache_size="$(( mb * 3 / 4 ))MB" \
	-c maintenance_work_mem="${maintenance}MB" -c work_mem="${work}MB"
`

const valkeyStart = `set -eu
password="${@PASSWORD@:?the database password is not set}"
limit=$(cat /sys/fs/cgroup/memory.max 2> /dev/null || echo max)
if [ "$limit" = max ]; then
	limit=$(( $(awk '/^MemTotal:/ { print $2 }' /proc/meminfo) * 1024 ))
fi
conf=$(mktemp)
{
	echo "bind 127.0.0.1"
	echo "port @PORT@"
	echo "requirepass $password"
	echo "maxmemory $(( limit / 100 * @MEMORY_PERCENT@ ))"
	echo 'save ""'
@PERSISTENCE@
} > "$conf"
chown valkey:valkey "$conf"
exec setpriv --reuid=valkey --regid=valkey --clear-groups valkey-server "$conf"
`

const valkeyDurable = `	echo "dir @MOUNT@/data"
	echo "appendonly yes"
	echo "appendfsync everysec"
	echo "maxmemory-policy noeviction"
	if [ -L @MOUNT@/data ]; then
		echo "lazycloud: the data directory is a symbolic link" >&2
		exit 78
	fi
	if [ "$(stat -c %U:%G @MOUNT@/data)" != valkey:valkey ]; then
		chown -hR valkey:valkey @MOUNT@/data
	fi
	chmod 0700 @MOUNT@/data`

const valkeyCache = `	echo "dir /tmp"
	echo "appendonly no"
	echo "maxmemory-policy allkeys-lru"`

type engine struct {
	name               apitypes.DatabaseEngine
	port               int
	images             []string
	major              int32
	image              string
	stopSignal         string
	probe              func(port, password string) []string
	probeNeedsPassword bool
}

func engineNames() []apitypes.DatabaseEngine {
	return []apitypes.DatabaseEngine{apitypes.Postgres, apitypes.Valkey}
}

// Postgres stops on INT without waiting for its clients to leave, and
// Valkey saves and stops on TERM. pg_isready exits 0 when the server accepts
// connections, 1 while it starts up or recovers and 2 when nothing answers:
// a Postgres that accepted connections once and now recovers is alive.
// valkey-cli exits 0 on an error reply such as NOAUTH or LOADING unless -e
// is given, and reads its password from VALKEYCLI_AUTH.
func engineOf(name apitypes.DatabaseEngine) (engine, error) {
	e, err := engineNamed(name)
	if err != nil {
		return engine{}, err
	}
	e.image, e.major = e.images[0], platformimages.Major(e.images[0])
	return e, nil
}

// ErrNoEngineImage means the platform pins no image of that major version
// of the engine, so a database of it cannot start.
var ErrNoEngineImage = errors.New("the platform runs no image of that version of the engine")

func engineAt(name apitypes.DatabaseEngine, major int32) (engine, error) {
	e, err := engineNamed(name)
	if err != nil {
		return engine{}, err
	}
	for _, image := range e.images {
		if platformimages.Major(image) == major {
			e.image, e.major = image, major
			return e, nil
		}
	}
	return engine{}, fmt.Errorf("%w: %s %d", ErrNoEngineImage, name, major)
}

func engineNamed(name apitypes.DatabaseEngine) (engine, error) {
	switch name {
	case apitypes.Postgres:
		return engine{
			name: name, port: postgresPort, images: platformimages.PostgresImages(), stopSignal: "INT",
			probe: func(port, _ string) []string {
				return []string{"sh", "-c", `
pg_isready -q -h 127.0.0.1 -p ` + port + `
case $? in
0) : > ` + postgresAccepted + ` ;;
1) [ -e ` + postgresAccepted + ` ] ;;
*) false ;;
esac`}
			},
		}, nil
	case apitypes.Valkey:
		return engine{
			name: name, port: valkeyPort, images: platformimages.ValkeyImages(), stopSignal: "TERM", probeNeedsPassword: true,
			probe: func(port, password string) []string {
				return []string{"sh", "-c", `VALKEYCLI_AUTH="$` + password + `" exec valkey-cli -e -h 127.0.0.1 -p ` + port + ` ping`}
			},
		}, nil
	}
	return engine{}, apitypes.Invalid("unknown database engine %q", name)
}

// Runtime is what a host needs to run an engine and tell that it is alive.
type Runtime struct {
	Image      string
	StopSignal string
	Probe      []string
}

// ErrNoProbePassword means a release names no password secret, or one that
// is not a shell variable name, and its engine's probe signs in.
var ErrNoProbePassword = errors.New("the release names no password secret its engine's probe signs in with")

// RuntimeOf returns how a host runs a database of name made at major, for a
// release that listens on port and is given secrets.
func RuntimeOf(name apitypes.DatabaseEngine, major int32, port int, secrets []string) (Runtime, error) {
	e, err := engineAt(name, major)
	if err != nil {
		return Runtime{}, err
	}
	var password string
	if e.probeNeedsPassword {
		found := false
		if password, found = passwordSecretIn(secrets); !found || !secretVariable.MatchString(password) {
			return Runtime{}, ErrNoProbePassword
		}
	}
	return Runtime{Image: e.image, StopSignal: e.stopSignal, Probe: e.probe(strconv.Itoa(port), password)}, nil
}

func secretStem(name string) string {
	return secrets.DatabasePrefix + strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
}

func URLSecret(name string) string { return secretStem(name) + "_URL" }

func PasswordSecret(name string) string { return secretStem(name) + passwordSuffix }

func passwordSecretIn(names []string) (string, bool) {
	for _, name := range names {
		if strings.HasSuffix(name, passwordSuffix) {
			return name, true
		}
	}
	return "", false
}

func (e engine) start(name string, durable bool) []string {
	replace := []string{"@MOUNT@", VolumeMount, "@PORT@", strconv.Itoa(e.port), "@PASSWORD@", PasswordSecret(name)}
	if e.name == apitypes.Postgres {
		return []string{"bash", "-c", strings.NewReplacer(replace...).Replace(postgresStart)}
	}
	persistence, percent := valkeyCache, valkeyCacheMemoryPercent
	if durable {
		persistence, percent = valkeyDurable, valkeyDurableMemoryPercent
	}
	script := strings.Replace(valkeyStart, "@PERSISTENCE@", persistence, 1)
	return []string{"sh", "-c", strings.NewReplacer(append(replace, "@MEMORY_PERCENT@", strconv.Itoa(percent))...).Replace(script)}
}

func hostOf(name string) (string, error) {
	host, ok := execution.InternalName(control.DatabaseApp, name)
	if !ok {
		return "", apitypes.Invalid("database name %q cannot be part of an address", name)
	}
	return host, nil
}

func (e engine) url(name, password string) (string, error) {
	host, err := hostOf(name)
	if err != nil {
		return "", err
	}
	if e.name == apitypes.Postgres {
		return fmt.Sprintf("postgresql://postgres:%s@%s:%d/postgres", password, host, e.port), nil
	}
	return fmt.Sprintf("redis://:%s@%s:%d/0", password, host, e.port), nil
}

func (e engine) spec(name string, size compute.DatabaseSize, durable bool) apitypes.WorkloadSpec {
	command := e.start(name, durable)
	return apitypes.WorkloadSpec{
		Kind: apitypes.WorkloadKindPod, Name: name, Image: apitypes.ImageSpec{PythonVersion: apitypes.N312},
		Resources:       apitypes.Resources{CpuMillis: int(size.CPUMillis), MemoryMib: int(size.MemoryBytes >> 20)},
		KeepWarmSeconds: new(-1), Secrets: &[]string{PasswordSecret(name)},
		Pod: &apitypes.PodSpec{
			Kind: apitypes.PodKindDatabase, Command: &command, Ports: &map[string]int{string(e.name): e.port},
			Database: &apitypes.PodDatabase{Engine: e.name, Size: size.Name, Durable: durable},
		},
	}
}
