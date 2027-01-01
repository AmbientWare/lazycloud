package databases

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/control"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/platformimages"
)

const (
	postgresPort = 5432
	valkeyPort   = 6379

	// A durable Valkey rewrites its append-only file from a forked child,
	// and every page written meanwhile is copied, so half the container's
	// memory stays free for the copy, the rewrite buffer and client buffers.
	// A cache forks only to copy itself to a replica and keeps a quarter
	// free for fragmentation and client buffers.
	valkeyDurableMemoryPercent = 50
	valkeyCacheMemoryPercent   = 75

	engineUser       = "lazycloud"
	replicationUser  = "lazycloud_replication"
	probeUser        = "lazycloud_probe"
	managedRole      = "lazycloud_credentials"
	platformDatabase = "lazycloud"

	stateDir         = "/tmp/lazycloud"
	postgresSocket   = "/tmp/lazycloud-postgres"
	valkeyUsers      = stateDir + "/valkey-users"
	postgresAccepted = stateDir + "/postgres-accepted"
	postgresStandby  = stateDir + "/postgres-standby"
	postgresSeeding  = stateDir + "/postgres-seeding"
	postgresClosed   = "public.closed_databases"
	postgresBarrier  = stateDir + "/postgres-barrier"
	valkeyAnswered   = stateDir + "/valkey-answered"
	valkeyStandby    = stateDir + "/valkey-standby"

	standbyApplicationName = "lazycloud_standby"
	standbySlot            = "lazycloud_standby"

	VolumeMount = "/var/lib/lazycloud/database"

	PlatformUID uint32 = 1 << 20
)

const unconvertedExit = 76

const readStdin = `{ IFS= read -r password; IFS= read -r replication; credentials=$(cat); } || :
exec < /dev/null
`

// Every platform session resets what a database or role setting could make
// of it: a search path that resolves names to a tenant's objects, a role it
// would act as, libraries it would load and limits that would end or refuse
// its work. A client's options outrank database and role settings.
//
// A platform session's commits do not wait for the standby. One that did
// would hang while the standby is away, and with it the order to commit
// without the standby.
const postgresOptions = `-c search_path=pg_catalog,pg_temp -c role=none -c local_preload_libraries= ` +
	`-c default_transaction_read_only=off -c statement_timeout=0 -c lock_timeout=0 -c idle_session_timeout=0 ` +
	`-c idle_in_transaction_session_timeout=0 -c transaction_timeout=0 -c default_transaction_isolation=read\ committed ` +
	`-c synchronous_commit=local`

const postgresHBA = `local all ` + engineUser + ` scram-sha-256
host all ` + engineUser + ` all reject
host replication ` + replicationUser + ` 127.0.0.1/32 scram-sha-256
host ` + platformDatabase + ` ` + replicationUser + ` 127.0.0.1/32 scram-sha-256
host all ` + replicationUser + ` all reject
host ` + platformDatabase + ` all all reject
host all all 127.0.0.1/32 scram-sha-256`

// Single-user mode exits 0 after an error, so its output is captured,
// searched for errors and never printed with a password in it.
//
// A commit in single-user mode waits for the synchronous standby that
// postgresql.auto.conf names and no single-user server has, so that run
// names none on its command line.
//
// The copy's and the rewind's connections must not carry the standby's
// name, or the primary would count them as its synchronous standby.
//
// pg_rewind needs a directory that was shut down, so a primary's directory
// that was not first recovers in single-user mode, which Postgres refuses
// on a standby's directory. pg_rewind reads the directory's write-ahead log
// back to the last checkpoint the histories share, and recovery ends with
// checkpoints that recycle what lies before them, so that run keeps every
// segment the directory holds. pg_rewind needs every hint bit change in the
// write-ahead log, which data checksums give, and full pages after each
// checkpoint, so full_page_writes is fixed on the command line. Recovery
// after a rewind starts from that shared checkpoint and pg_rewind brings
// only the write-ahead log the primary still holds, so a rewind that leaves
// no segment for that checkpoint is replaced by a copy.
//
// A primary recycles write-ahead log its standby has yet to receive unless a
// replication slot the standby streams from holds it, and a busy primary
// writes faster than a standby receives. Postgres drops what a slot holds
// once it lies more than max_slot_wal_keep_size behind and keeps serving. A
// slot Postgres has emptied that way can never be streamed from again, so the
// standby drops it before it copies and the primary makes a new one.
const postgresStart = `set -euo pipefail
mount=@MOUNT@
data=$mount/data
init=$mount/init
next=$mount/next
seed=$mount/seed
marker=$mount/platform/node
programs=$mount/platform/programs
converted=$mount/platform/converted
attempted=$mount/platform/attempted
major=@MAJOR@
bin=
options='` + postgresOptions + `'
silent=10
keep_idle=4
keep_every=2
keep_count=3

fail() {
	echo "lazycloud: $1" >&2
	exit 78
}

role="${LAZYCLOUD_DATABASE_ROLE:-}"
case "$role" in
primary | standby) ;;
*) fail "unknown database role: $role" ;;
esac
epoch="${LAZYCLOUD_DATABASE_EPOCH:?the cluster epoch is not set}"
[ -n "$password" ] || fail "the engine password was not given"
[ -n "$replication" ] || fail "the replication password was not given"
owner=$(awk '$1 == "postgres" { print $3 }' <<< "$credentials")
[ -n "$owner" ] || fail "the database's default credential was not given"
rm -rf ` + stateDir + ` ` + postgresSocket + `
install -d -m 0755 -o lazycloud -g lazycloud ` + stateDir + `
install -d -m 0755 -o engine -g engine ` + postgresSocket + `

[ ! -L "$data" ] || fail "the data directory is a symbolic link"
[ ! -L "$mount/platform" ] || fail "the marker directory is a symbolic link"
install -d -m 0755 -o lazycloud -g lazycloud "$mount/platform"
last=
if [ -s "$marker" ]; then
	read -r last _ < "$marker" || true
fi

conf=$(mktemp -d)
cat > "$conf/pg_hba.conf" <<'HBA'
` + postgresHBA + `
HBA
: > "$conf/pg_ident.conf"
printf '*:*:*:` + replicationUser + `:%s\n' "$replication" > "$conf/pgpass"
chown engine:engine "$conf/pgpass"
chmod 0600 "$conf/pgpass"
chmod 0755 "$conf"
chmod 0644 "$conf/pg_hba.conf" "$conf/pg_ident.conf"

` + postgresMark + postgresSlot + `
# The engine uid writes the control file and the primary answers what it
# likes, and bash runs commands it finds in an arithmetic subscript, so a
# value read from either is matched where it is read and refused unless it
# has the form asked for.
number='^[0-9]{1,20}$'
position='^[0-9A-F]{1,8}/[0-9A-F]{1,8}$'

matched() {
	[[ "$1" =~ $2 ]] || {
		echo "lazycloud: the database gave a malformed $3" >&2
		return 1
	}
	printf '%s\n' "$1"
}

control() {
	matched "$(LC_ALL=C "${bin}pg_controldata" "$data" | sed -n "s/^$1: *//p")" "$2" "$1"
}

lsn() {
	echo $(( (16#${1%/*} << 32) + 16#${1#*/} ))
}

identify() {
	local system timeline
	read -r system timeline _ < <(PGPASSFILE=$conf/pgpass psql -XAtqw -F ' ' "$upstream replication=1" -c IDENTIFY_SYSTEM) || return 1
	matched "$system" "$number" "system identifier" > /dev/null && matched "$timeline" "$number" timeline > /dev/null || return 1
	echo "$system $timeline"
}

primary_sql() {
	PGPASSFILE=$conf/pgpass PGOPTIONS=$options psql -XAtqw "$upstream dbname=` + platformDatabase + `" -c "$1"
}

single() {
	local dir=$1 db=$2
	shift 2
	gosu engine "${bin}postgres" --single -D "$dir" -c synchronous_standby_names= \
		-c password_encryption=scram-sha-256 -c log_statement=none -c log_min_duration_statement=-1 \
		-c log_min_duration_sample=-1 -c log_min_error_statement=panic -c logging_collector=off -c log_destination=stderr \
		-c debug_print_parse=off -c debug_print_rewritten=off -c debug_print_plan=off \
		-c shared_preload_libraries= -c session_preload_libraries= -c local_preload_libraries= \
		-c search_path=pg_catalog,pg_temp -c dynamic_library_path='$libdir' "$@" "$db" 2>&1
}

setup() {
	local out status
	set +e
	out=$(single "$1" "$2")
	status=$?
	set -e
	if [ "$status" -ne 0 ] || printf '%s\n' "$out" | grep -Eq '(ERROR|FATAL|PANIC):'; then
		printf '%s\n' "$out" | grep -E '(ERROR|FATAL|PANIC):' | sed -e "s/$password/[password]/g" -e "s/$replication/[password]/g" >&2 || true
		fail "$3"
	fi
	if printf '%s\n' "$out" | grep -q 'automatic recovery in progress'; then
		printf '%s\n' "$out" | sed -e 's/^\(backend> \)*//' -e "s/$password/[password]/g" -e "s/$replication/[password]/g" | grep -F ' LOG:  ' >&2 || true
	fi
}

shut_down() {
	[ "$(control 'Database cluster state' '^[a-z ]+$')" = 'shut down' ]
}

judge() {
	local mine at ends=0 fork held system
	system=$(control 'Database system identifier' "$number") || return 1
	if [ "$system" != "$1" ]; then
		echo "copy the data directory belongs to another database"
		return
	fi
	if [ ! -e "$data/standby.signal" ] && ! shut_down; then
		echo "rewind the data directory ran as a primary and was not shut down"
		return
	fi
	mine=$(control "Min recovery ending loc's timeline" "$number") || return 1
	at=$(control 'Minimum recovery ending location' "$position") || return 1
	if [ "$mine" = 0 ]; then
		mine=$(control "Latest checkpoint's TimeLineID" "$number") || return 1
		at=$(control "Latest checkpoint's REDO location" "$position") || return 1
		if shut_down; then
			ends=1
		fi
	fi
	if [ "$mine" -gt "$2" ]; then
		echo "rewind the data directory is on timeline $mine and the primary on $2"
		return
	fi
	if [ "$mine" -lt "$2" ]; then
		fork=$(PGPASSFILE=$conf/pgpass psql -XAtqw "$upstream replication=1" -c "TIMELINE_HISTORY $2" |
			awk -v mine="$mine" '{ sub(/^.*\|/, "") } $1 == mine { print $2 }') || return 1
		[ -z "$fork" ] || fork=$(matched "$fork" "$position" "timeline history") || return 1
		if [ -z "$fork" ] || [ "$(( $(lsn "$at") + ends ))" -gt "$(lsn "$fork")" ]; then
			echo "rewind the data directory is past the point the primary left timeline $mine"
			return
		fi
	fi
	held=$(primary_sql "select count(*) > 0 from pg_catalog.pg_ls_waldir() where name ~ '^[0-9A-F]{24}\$' and pg_catalog.substr(name, 9) = pg_catalog.substr(pg_catalog.pg_walfile_name('$at'), 9)") || return 1
	if [ "$held" != t ]; then
		echo "copy the primary no longer holds the write-ahead log from $at"
	elif [ "$(slot_of primary_sql)" = lost ]; then
		echo "copy the primary dropped the write-ahead log it held for this standby"
	fi
}

slotted() {
	case "$(slot_of primary_sql)" in
	lost)
		primary_sql "select pg_catalog.pg_drop_replication_slot(slot_name) from pg_catalog.pg_replication_slots where slot_name = '` + standbySlot + `' and wal_status = 'lost' and not active" > /dev/null
		echo "the primary dropped the write-ahead log it held for this standby" >&2
		return 1
		;;
	none)
		echo "the primary holds no write-ahead log for this standby yet" >&2
		return 1
		;;
	"")
		echo "the primary does not answer" >&2
		return 1
		;;
	esac
}

await_primary() {
	local tries=0
	until "$@" 2> "$conf/error"; do
		if [ $(( tries++ % 30 )) -eq 0 ]; then
			echo "lazycloud: waiting for the primary: $(tail -n 1 "$conf/error")" >&2
		fi
		sleep 1
	done
}

judged() {
	local answer
	answer=$(identify) && verdict=$(judge $answer)
}

rewind() {
	local began=$SECONDS first held segment
	echo "lazycloud: rewinding the data directory to the primary: $why" >&2
	if ! shut_down; then
		segment=$(control 'Bytes per WAL segment' "$number") || return 1
		held=$(( $(du -sm "$data/pg_wal" | cut -f1) + segment / 1048576 ))
		single "$data" ` + platformDatabase + ` -c wal_keep_size="${held}MB" < /dev/null | grep -F ' LOG:  ' >&2 || true
		shut_down || return 1
	fi
	await_primary slotted
	mark rewinding || return 1
	gosu engine env PGPASSFILE="$conf/pgpass" PGOPTIONS="$options" pg_rewind -D "$data" \
		--source-server="$upstream dbname=` + platformDatabase + `" --no-ensure-shutdown >&2 || return 1
	if [ -e "$data/backup_label" ]; then
		first=$(sed -n 's/^START WAL LOCATION: .*(file [0-9A-F]\{8\}\([0-9A-F]\{16\}\))$/\1/p' "$data/backup_label")
		[ -n "$first" ] && [ -n "$(find "$data/pg_wal" -maxdepth 1 -name "????????$first")" ] || return 1
	fi
	install -m 0600 -o engine -g engine /dev/null "$data/standby.signal" || return 1
	sync -f "$data"
	await_primary judged
	[ -z "$verdict" ] || return 1
	echo "lazycloud: rewound the data directory in $(( SECONDS - began )) s" >&2
}

create_cluster() {
	local pwfile
	rm -rf "$1"
	install -d -m 0700 -o engine -g engine "$1"
	pwfile=$(mktemp)
	printf '%s\n' "$password" > "$pwfile"
	chown engine "$pwfile"
	gosu engine initdb -D "$1" --username=` + engineUser + ` --pwfile="$pwfile" --auth=scram-sha-256 \
		--data-checksums --encoding=UTF8 --locale=C.UTF-8 > /dev/null || return 1
	rm -f "$pwfile"
}

written() {
	matched "$(head -c 8 "$data/PG_VERSION")" "$number" version
}

unconvert() {
	if [ -e "$data/global/pg_control.old" ]; then
		mv -fT "$data/global/pg_control.old" "$data/global/pg_control"
		sync -f "$data"
	fi
	rm -rf "$next"
}

unconverted() {
	trap - EXIT
	unconvert
	exit @UNCONVERTED@
}

adopt() {
	if [ -d "$next" ]; then
		rm -rf "$data"
		mv -T "$next" "$data"
	fi
	sync -f "$data"
	rm -f "$converted"
	sync "${converted%/*}"
}

# A conversion is tried once: a container that finds it was tried under this
# epoch and did not finish restores the data as it was, so the old version
# can run on it however the first container ended.
convert() {
	local from=$1 began=$SECONDS old=$programs/usr/lib/postgresql/$1/bin work server name names
	trap unconverted EXIT
	unconvert
	[ "$(cat "$attempted" 2> /dev/null)" != "$epoch" ] || fail "an earlier conversion to Postgres $major did not finish"
	printf '%s\n' "$epoch" > "$attempted"
	sync "$attempted" "${attempted%/*}"
	[ -x "$old/postgres" ] || fail "the disk does not hold the programs of Postgres $from"
	echo "lazycloud: converting the database from Postgres $from to $major" >&2
	bin=$old/
	setup "$data" ` + platformDatabase + ` "the database could not be prepared for Postgres $major" <<'SQL'
create table if not exists ` + postgresClosed + ` (name name primary key);
insert into ` + postgresClosed + ` select datname from pg_database where not datallowconn and datname <> 'template0' on conflict do nothing;
update pg_database set datallowconn = true where datname in (select name from ` + postgresClosed + `);
SQL
	shut_down || fail "the database was not shut down on Postgres $from"
	bin=
	create_cluster "$next" || fail "a Postgres $major data directory could not be made"
	setup "$next" template0 "the Postgres $major data directory could not be prepared" <<'SQL'
` + postgresHold + `
SQL
	work=$(mktemp -d)
	echo 'local all ` + engineUser + ` trust' > "$work/pg_hba.conf"
	chown -R engine:engine "$work"
	server="-c hba_file=$work/pg_hba.conf -c ident_file=$conf/pg_ident.conf -c synchronous_standby_names="
	server="$server -c max_locks_per_transaction=2048 -c shared_preload_libraries= -c session_preload_libraries= -c local_preload_libraries="
	if ! (cd "$work" && gosu engine env PGOPTIONS="$options" pg_upgrade --link --jobs=2 --username=` + engineUser + ` \
		--old-bindir="$old" --new-bindir="/usr/lib/postgresql/$major/bin" --old-datadir="$data" --new-datadir="$next" \
		--socketdir="$work" --old-options="$server" --new-options="$server") > "$work/log" 2>&1; then
		tail -n 40 "$work/log" >&2
		gosu engine find "$next/pg_upgrade_output.d" -type f -name '*.txt' -exec cat {} + >&2 2> /dev/null || true
		gosu engine find "$next/pg_upgrade_output.d" -type f -name 'pg_upgrade_dump_*.log' \
			-exec grep -hE '(from TOC entry|error:|ERROR:|DETAIL:|HINT:)' {} + >&2 2> /dev/null || true
		fail "Postgres $major does not take the database as it is"
	fi
	names=$(single "$next" ` + platformDatabase + ` <<< 'select datname from pg_database' | sed -n 's/^.* 1: datname = "\(.*\)"\t(typeid = .*$/\1/p')
	while IFS= read -r name; do
		setup "$next" "$name" "the converted database $name could not be released" <<'SQL'
` + postgresRelease + `
SQL
	done <<< "$names"
	sync -f "$next"
	trap - EXIT
	: > "$converted"
	sync "$converted" "${converted%/*}"
	rm -rf "$work"
	echo "lazycloud: converted the database in $(( SECONDS - began )) s" >&2
}

# pg_upgrade runs the old version's programs too, which the new version's
# image does not have. The copy and the new data directory need the space.
keep_programs() {
	local free
	free=$(( $(df -Pk "$mount" | awk 'NR == 2 { print $4 }') / 1024 ))
	[ "$free" -ge 300 ] || fail "an upgrade needs 300 MiB free on the disk and it has $free"
	rm -rf "$programs"
	install -d -m 0755 "$programs"
	cp -a --parents "/usr/lib/postgresql/$major" "/usr/share/postgresql/$major" /usr/share/postgresql/postgresql.conf.sample "$programs"
	sync -f "$programs"
}

if [ -e "$converted" ]; then
	adopt
fi
if [ "$role" = primary ] && [ -s "$data/PG_VERSION" ]; then
	from=$(written) || fail "the data directory names no version"
	if [ "$from" -gt "$major" ]; then
		fail "the data directory is of Postgres $from, which Postgres $major cannot read"
	elif [ "$from" -lt "$major" ]; then
		: > ` + postgresSeeding + `
		convert "$from"
		adopt
	else
		unconvert
	fi
	rm -rf "$programs" "$attempted"
fi

recovery=()
if [ "$role" = standby ]; then
	: > ` + postgresStandby + `
	: "${LAZYCLOUD_DATABASE_PRIMARY_HOST:?the host of the primary is not set}"
	: "${LAZYCLOUD_DATABASE_PRIMARY_PORT:?the port of the primary is not set}"
	` + postgresUpstream + `
	upstream="${upstream}user=` + replicationUser + ` passfile=$conf/pgpass connect_timeout=5 keepalives_idle=$keep_idle"
	upstream="$upstream keepalives_interval=$keep_every keepalives_count=$keep_count tcp_user_timeout=$(( silent * 1000 ))"
	verdict=
	if [ ! -s "$data/PG_VERSION" ]; then
		verdict="copy the data directory is empty"
	elif [ "$last" = seeding ]; then
		verdict="copy an earlier copy did not finish"
	elif [ "$last" = rewinding ]; then
		verdict="copy an earlier rewind did not finish"
	elif [ "$(written)" != "$major" ]; then
		verdict="copy the data directory is of another version"
	elif [ "$last" = standby ] && [ -e "$data/standby.signal" ]; then
		judged 2> /dev/null || verdict=
	else
		: > ` + postgresSeeding + `
		await_primary judged
	fi
	read -r plan why <<< "$verdict"
	if [ "$plan" = rewind ] && [ -e "$data/standby.signal" ]; then
		plan=copy
	fi
	if [ -n "$plan" ]; then
		if [ "${LAZYCLOUD_DATABASE_REBUILD:-}" != 1 ]; then
			echo "lazycloud: asking the server before the data directory changes: $why" >&2
			exit 77
		fi
		: > ` + postgresSeeding + `
		if [ "$plan" = rewind ] && ! rewind; then
			plan=copy why="the rewind failed"
		fi
	fi
	if [ "$plan" = copy ]; then
		await_primary slotted
		echo "lazycloud: copying the database from the primary: $why" >&2
		began=$SECONDS
		mark seeding
		rm -rf "$data" "$seed"
		install -d -m 0700 -o engine -g engine "$seed"
		until await_primary slotted
			gosu engine env PGPASSFILE="$conf/pgpass" pg_basebackup -d "$upstream" -D "$seed" \
				--checkpoint=fast --wal-method=stream --slot=` + standbySlot + ` --no-password; do
			sleep 2
			rm -rf "$seed"
			install -d -m 0700 -o engine -g engine "$seed"
		done
		install -m 0600 -o engine -g engine /dev/null "$seed/standby.signal"
		mv -T "$seed" "$data"
		sync -f "$data"
		echo "lazycloud: copied the database from the primary in $(( SECONDS - began )) s" >&2
	elif [ -z "$plan" ] && [ ! -e "$data/standby.signal" ]; then
		echo "lazycloud: the data directory ran as a primary and follows the primary as it is" >&2
		install -m 0600 -o engine -g engine /dev/null "$data/standby.signal"
		sync -f "$data"
	fi
	mark standby
	recovery=(-c "primary_conninfo=$upstream application_name=` + standbyApplicationName + `" -c primary_slot_name=` + standbySlot + `)
elif [ "$last" = seeding ] || [ "$last" = rewinding ]; then
	fail "the volume holds an unfinished copy or rewind of the primary"
elif [ -e "$data/standby.signal" ]; then
	: > ` + postgresStandby + `
	recovery=(-c primary_conninfo=)
elif [ ! -s "$data/PG_VERSION" ]; then
	[ -z "$last" ] || fail "the data directory is empty and last ran as a $last"
	create_cluster "$init"
	setup "$init" postgres "the database could not be set up" <<'SQL'
` + postgresSetup + `
SQL
	setup "$init" ` + platformDatabase + ` "the database could not be set up" <<'SQL'
` + postgresRewindGrants + `
SQL
	mv -T "$init" "$data"
	sync -f "$data"
fi
if [ "$(stat -c %U:%G "$data")" != engine:engine ]; then
	chown -hR engine:engine "$data"
fi
chmod 0700 "$data"
if [ "$role" = primary ] && [ "@UPGRADES@" = 1 ]; then
	trap unconverted EXIT
	keep_programs
	trap - EXIT
fi

if [ "${#recovery[@]}" -eq 0 ]; then
	mark primary
	names=
	if [ "${LAZYCLOUD_DATABASE_SYNC:-0}" = 1 ]; then
		names=` + standbyApplicationName + `
	fi
	setup "$data" ` + platformDatabase + ` "the database's passwords could not be set" <<SQL
ALTER ROLE ` + engineUser + ` PASSWORD '$password';
ALTER ROLE ` + replicationUser + ` PASSWORD '$replication';
GRANT pg_use_reserved_connections TO ` + replicationUser + `;
ALTER ROLE postgres PASSWORD '$owner';
ALTER SYSTEM SET synchronous_standby_names = '$names';
do \$\$ begin if to_regclass('` + postgresClosed + `') is not null then update pg_database set datallowconn = false where datname in (select name from ` + postgresClosed + `); drop table ` + postgresClosed + `; end if; end \$\$;
SQL
fi
rm -f ` + postgresSeeding + `

limit=$(cat /sys/fs/cgroup/memory.max 2> /dev/null || echo max)
if [ "$limit" = max ]; then
	limit=$(( $(awk '/^MemTotal:/ { print $2 }' /proc/meminfo) * 1024 ))
fi
mb=$(( limit / 1048576 ))
maintenance=$(( mb / 16 ))
if [ "$maintenance" -gt 2048 ]; then maintenance=2048; fi
work=$(( mb / 800 ))
if [ "$work" -lt 4 ]; then work=4; fi
# A standby does not start with a lower max_connections than its primary's.
connections=200
superuser=3
reserved=$(( connections - superuser - mb / 10 ))
if [ "$reserved" -lt 3 ]; then reserved=3; fi
keep=$(( $(df -Pk "$mount" | awk 'NR == 2 { print $2 }') / 1024 / 4 ))

exec gosu engine postgres -D "$data" \
	-c hba_file="$conf/pg_hba.conf" -c ident_file="$conf/pg_ident.conf" \
	-c listen_addresses=127.0.0.1 -c port=@PORT@ -c unix_socket_directories=` + postgresSocket + ` \
	-c archive_mode=off -c archive_command= -c archive_library= -c restore_command= \
	-c shared_preload_libraries= -c session_preload_libraries= -c local_preload_libraries= -c dynamic_library_path='$libdir' \
	-c password_encryption=scram-sha-256 -c dynamic_shared_memory_type=sysv \
	-c max_connections="$connections" -c superuser_reserved_connections="$superuser" -c reserved_connections="$reserved" -c shared_buffers="$(( mb / 4 ))MB" -c effective_cache_size="$(( mb * 3 / 4 ))MB" \
	-c maintenance_work_mem="${maintenance}MB" -c work_mem="${work}MB" \
	-c hot_standby=on -c full_page_writes=on -c wal_sender_timeout="${silent}s" -c wal_receiver_timeout="${silent}s" \
	-c tcp_keepalives_idle="$keep_idle" -c tcp_keepalives_interval="$keep_every" -c tcp_keepalives_count="$keep_count" \
	-c max_slot_wal_keep_size="${keep}MB" "${recovery[@]}"
`

const postgresSetup = `CREATE DATABASE ` + platformDatabase + `;
REVOKE ALL ON DATABASE ` + platformDatabase + ` FROM PUBLIC;
CREATE ROLE postgres LOGIN CREATEDB CREATEROLE;
ALTER DATABASE postgres OWNER TO postgres;
ALTER ROLE postgres SET createrole_self_grant = 'set, inherit';
CREATE ROLE ` + replicationUser + ` LOGIN REPLICATION;
GRANT pg_monitor TO ` + replicationUser + `;
GRANT CONNECT ON DATABASE ` + platformDatabase + ` TO ` + replicationUser + `;
CREATE ROLE ` + managedRole + ` NOLOGIN;`

// pg_upgrade restores the schema as the engine's superuser, and Postgres
// evaluates a function called with constants, and a domain's checks, where a
// restored statement names them. Until the restore is over every function a
// tenant could have written carries a setting Postgres does not know, which
// fails its call before its body runs, and a domain's checks are of a kind
// Postgres passes over.
const (
	postgresHeldCall  = `a function cannot run while its database is converted=1`
	postgresHeldCheck = `-`

	postgresHold = `CREATE FUNCTION pg_catalog.lazycloud_hold() RETURNS event_trigger LANGUAGE plpgsql SET search_path = pg_catalog AS $$ begin ` +
		`update pg_proc f set proconfig = array_append(f.proconfig, '` + postgresHeldCall + `') from pg_event_trigger_ddl_commands() made, pg_language l ` +
		`where made.classid = 'pg_proc'::regclass and f.oid = made.objid and l.oid = f.prolang and l.lanname not in ('internal', 'c'); ` +
		`update pg_constraint k set contype = '` + postgresHeldCheck + `' from pg_event_trigger_ddl_commands() made ` +
		`where made.classid = 'pg_type'::regclass and k.contypid = made.objid and k.contype = 'c'; end $$;
CREATE EVENT TRIGGER lazycloud_hold ON ddl_command_end WHEN TAG IN ('CREATE FUNCTION', 'CREATE PROCEDURE', 'CREATE DOMAIN', 'ALTER DOMAIN') EXECUTE FUNCTION pg_catalog.lazycloud_hold();`

	postgresRelease = `DROP EVENT TRIGGER lazycloud_hold;
DROP FUNCTION pg_catalog.lazycloud_hold();
UPDATE pg_proc SET proconfig = nullif(array_remove(proconfig, '` + postgresHeldCall + `'), '{}') WHERE '` + postgresHeldCall + `' = ANY (proconfig);
UPDATE pg_constraint SET contype = 'c' WHERE contype = '` + postgresHeldCheck + `';`
)

const postgresRewindGrants = `GRANT EXECUTE ON FUNCTION pg_catalog.pg_ls_dir(text, boolean, boolean), pg_catalog.pg_stat_file(text, boolean), ` +
	`pg_catalog.pg_read_binary_file(text), pg_catalog.pg_read_binary_file(text, bigint, bigint, boolean) TO ` + replicationUser + `;`

const postgresPassfile = `PGPASSFILE=$(mktemp)
export PGPASSFILE
trap 'rm -f "$PGPASSFILE"' EXIT
pgpass() {
	local escaped=${2//\\/\\\\}
	printf '*:*:*:%s:%s\n' "$1" "${escaped//:/\\:}"
}
{
	pgpass ` + engineUser + ` "$password"
	pgpass ` + replicationUser + ` "$replication"
} > "$PGPASSFILE"`

const postgresUpstream = `upstream="host=${LAZYCLOUD_DATABASE_PRIMARY_HOST:-} port=${LAZYCLOUD_DATABASE_PRIMARY_PORT:-} "`

const postgresSlot = `slot_of() {
	"$1" "select coalesce((select wal_status from pg_catalog.pg_replication_slots where slot_name = '` + standbySlot + `'), 'none')" 2> /dev/null || true
}
`

const postgresMark = `mark() {
	rm -f "$marker.new"
	printf '%s %s\n' "$1" "$epoch" > "$marker.new"
	sync "$marker.new"
	mv -f "$marker.new" "$marker"
	sync "${marker%/*}"
}
`

// A connection that asks for replication on a database is a walsender that
// also runs SQL, and walsenders have slots of their own: status and apply
// still answer when clients hold every one of max_connections.
const postgresLocal = `"host=` + postgresSocket + ` port=@PORT@ user=` + engineUser + ` dbname=` + platformDatabase +
	` replication=database connect_timeout=3"`

// A primary waits repl-diskless-sync-delay, 5 s unless told otherwise, for
// more replicas to share the copy it sends; a database has one.
//
// While a replica takes and loads a full copy, its primary queues every
// write for it and drops the replica once the queue passes
// client-output-buffer-limit, after which the copy starts over. The copy
// takes as long as the data is large and the data grows with memory, so the
// limit does too, and a replica that reconnects continues without a copy
// only while what it missed is still in repl-backlog-size. Neither counts
// toward maxmemory, so both come out of the memory left free beside it.
//
// Valkey's default user takes every command without a password unless told
// otherwise, so the node refuses to start without the default credential. A
// replica copies no user from its primary, so every node is given the
// credentials and none keeps them on its volume.
const valkeyStart = `set -eu
role="${LAZYCLOUD_DATABASE_ROLE:-}"
case "$role" in
primary) ;;
standby)
	primary="${LAZYCLOUD_DATABASE_PRIMARY_HOST:?the host of the primary is not set} ${LAZYCLOUD_DATABASE_PRIMARY_PORT:?the port of the primary is not set}"
	;;
*)
	echo "lazycloud: unknown database role: $role" >&2
	exit 78
	;;
esac
if [ -z "$password" ] || [ -z "$replication" ]; then
	echo "lazycloud: the engine's passwords were not given" >&2
	exit 78
fi
if ! printf '%s\n' "$credentials" | grep -q '^default '; then
	echo "lazycloud: the database's default credential was not given" >&2
	exit 78
fi
` + valkeyPermissions + `
rm -rf ` + stateDir + `
install -d -m 0755 -o lazycloud -g lazycloud ` + stateDir + `
if [ "$role" = standby ]; then
	: > ` + valkeyStandby + `
fi
limit=$(cat /sys/fs/cgroup/memory.max 2> /dev/null || echo max)
if [ "$limit" = max ]; then
	limit=$(( $(awk '/^MemTotal:/ { print $2 }' /proc/meminfo) * 1024 ))
fi
hashed() {
	printf '%s' "$1" | sha256sum | cut -d ' ' -f 1
}
conf=$(mktemp)
{
	echo "bind 127.0.0.1"
	echo "port @PORT@"
	echo "user ` + engineUser + ` on #$(hashed "$password") ~* &* +@all"
	echo "user ` + replicationUser + ` on #$(hashed "$replication") +psync +replconf +ping"
	echo "user ` + probeUser + ` on nopass -@all +ping"
	printf '%s\n' "$credentials" | while read -r name access verifier _; do
		[ -n "$name" ] || continue
		echo "user $name reset on $verifier ~* &* $(permissions "$access")"
	done
	echo "maxmemory $(( limit / 100 * @MEMORY_PERCENT@ ))"
	echo "repl-backlog-size $(( limit / 64 ))"
	echo "client-output-buffer-limit replica $(( limit / 16 )) 0 0"
	echo 'save ""'
	echo "repl-diskless-sync yes"
	echo "repl-diskless-sync-delay 0"
	if [ "$role" = standby ]; then
		echo "replicaof $primary"
		echo "masteruser ` + replicationUser + `"
		echo "masterauth $replication"
	fi
@PERSISTENCE@
} > "$conf"
printf '%s\n' "$credentials" | awk '$1 != "" && $1 != "default" { print $1 }' > ` + valkeyUsers + `
chown lazycloud:lazycloud ` + valkeyUsers + `
chown engine:engine "$conf"
exec setpriv --reuid=engine --regid=engine --clear-groups valkey-server "$conf"
`

const valkeyDurable = `	echo "dir @MOUNT@/data"
	echo "repl-diskless-load on-empty-db"
	echo "appendonly yes"
	echo "appendfsync everysec"
	echo "maxmemory-policy noeviction"
	if [ -L @MOUNT@/data ]; then
		echo "lazycloud: the data directory is a symbolic link" >&2
		exit 78
	fi
	if [ "$(stat -c %U:%G @MOUNT@/data)" != engine:engine ]; then
		chown -hR engine:engine @MOUNT@/data
	fi
	chmod 0700 @MOUNT@/data`

const valkeyCache = `	echo "dir /tmp"
	echo "repl-diskless-load flush-before-load"
	echo "appendonly no"
	echo "maxmemory-policy allkeys-lru"`

// A reload reaches the checkpointer some time after pg_reload_conf returns,
// and until then a commit does not wait for the standby that
// synchronous_standby_names now names. A checkpoint asked for after the
// walsender shows the reload ends only after the checkpointer has taken it
// too, so every commit confirmed without the standby lies before the
// position read after that checkpoint, the barrier, and the standby holds
// them all once it has flushed past it.
const postgresStatus = `set -euo pipefail
` + postgresPassfile + `
export PGOPTIONS='` + postgresOptions + `'
barrier=0/0
held=0
if [ -s ` + postgresBarrier + ` ]; then
	read -r barrier < ` + postgresBarrier + `
	held=1
fi
primary=0
if [ "${LAZYCLOUD_DATABASE_ROLE:-}" = primary ]; then
	primary=1
fi
names=
if [ "${LAZYCLOUD_DATABASE_SYNC:-0}" = 1 ]; then
	names=` + standbyApplicationName + `
fi
holds=0
if [ "$primary" = 1 ] && [ "${LAZYCLOUD_DATABASE_STANDBY:-0}" = 1 ]; then
	holds=1
fi
` + postgresUpstream + `
` + postgresSlot + postgresOnPrimary + `
state=$(psql -XAtqw -v ON_ERROR_STOP=1 -v barrier="$barrier" -v held="$held" \
	-v primary="$primary" -v names="$names" -v upstream="$upstream" -v holds="$holds" ` + postgresLocal + ` <<'SQL'
with engine as (
	select pg_catalog.pg_is_in_recovery() as recovering,
		pg_catalog.current_setting('synchronous_standby_names') = :'names' as named
), standby as (
	select state = 'streaming' as streaming, sync_state = 'sync' as sync,
		flush_lsn >= :'barrier'::pg_catalog.pg_lsn as past, replay_lsn
	from pg_catalog.pg_stat_replication
	where application_name = '` + standbyApplicationName + `'
	order by state = 'streaming' desc, flush_lsn desc nulls last
	limit 1
), upstream as (
	select status = 'streaming' as streaming from pg_catalog.pg_stat_wal_receiver limit 1
), slot as (
	select count(*) > 0 as kept from pg_catalog.pg_replication_slots where slot_name = '` + standbySlot + `'
)
select pg_catalog.format(E'role=%s\npeer_connected=%s\npeer_sync=%s\nlag_bytes=%s\napply=%s',
	case when recovering then 'standby' else 'primary' end,
	coalesce(case when recovering then upstream.streaming else standby.streaming end, false)::int,
	(not recovering and :held = 1 and coalesce(standby.sync and standby.past, false))::int,
	greatest(coalesce(case when recovering then pg_catalog.pg_wal_lsn_diff(pg_catalog.pg_last_wal_receive_lsn(), pg_catalog.pg_last_wal_replay_lsn())
		else pg_catalog.pg_wal_lsn_diff(pg_catalog.pg_current_wal_lsn(), standby.replay_lsn) end, 0), 0)::bigint,
	(slot.kept <> (:holds = 1) or case when :primary = 1
		then recovering or not named or (:'names' <> '' and :held = 0 and coalesce(standby.sync, false))
		else not recovering or not pg_catalog.starts_with(pg_catalog.current_setting('primary_conninfo'), :'upstream') end)::int)
from engine cross join slot left join standby on true left join upstream on true;
SQL
)
if [ "$primary" = 0 ] && [[ "$state" == role=standby$'\n'peer_connected=0$'\n'* ]] && [ "$(slot_of on_primary)" = lost ]; then
	state=${state/apply=0/apply=1}
fi
printf '%s\n' "$state"
`

const postgresOnPrimary = `on_primary() {
	timeout 3 psql -XAtqw -v ON_ERROR_STOP=1 \
		"${upstream}user=` + replicationUser + ` dbname=` + platformDatabase + ` connect_timeout=2" -c "$1"
}
`

const postgresApply = `set -euo pipefail
` + postgresPassfile + `
export PGOPTIONS='` + postgresOptions + `'
mount=@MOUNT@
marker=$mount/platform/node
role="${LAZYCLOUD_DATABASE_ROLE:?the database role is not set}"
epoch="${LAZYCLOUD_DATABASE_EPOCH:?the cluster epoch is not set}"
names=
if [ "${LAZYCLOUD_DATABASE_SYNC:-0}" = 1 ]; then
	names=` + standbyApplicationName + `
fi

` + postgresMark + `
sql() {
	psql -XAtqw -v ON_ERROR_STOP=1 ` + postgresLocal + ` "$@"
}

` + postgresCredentials + `
` + postgresUpstream + `
` + postgresSlot + postgresOnPrimary + `
release() {
	sql -c "select pg_catalog.pg_terminate_backend(active_pid) from pg_catalog.pg_replication_slots where slot_name = '` + standbySlot + `' and active" \
		-c "select pg_catalog.pg_drop_replication_slot(slot_name) from pg_catalog.pg_replication_slots where slot_name = '` + standbySlot + `' and not active" > /dev/null
}

engine=$(sql -c "select pg_catalog.pg_is_in_recovery()::int, pg_catalog.current_setting('synchronous_standby_names'), pg_catalog.current_setting('primary_conninfo')")
IFS='|' read -r recovering named follows <<< "$engine"
if [ "$role" = standby ]; then
	if [ "$recovering" != 1 ] || [ "${follows#"$upstream"}" = "$follows" ]; then
		exit 75
	fi
	if [ "$(slot_of on_primary)" = lost ]; then
		echo "lazycloud: the primary dropped the write-ahead log it held for this standby" >&2
		exit 75
	fi
	release
else
	if [ "${LAZYCLOUD_DATABASE_STANDBY:-0}" = 1 ]; then
		sql -c "select pg_catalog.pg_create_physical_replication_slot('` + standbySlot + `', true) where not exists (select from pg_catalog.pg_replication_slots where slot_name = '` + standbySlot + `')" > /dev/null
	else
		release
	fi
	settled=1
	if [ "$named" != "$names" ]; then
		rm -f ` + postgresBarrier + `
		sql -c "ALTER SYSTEM SET synchronous_standby_names = '$names'" -c "select pg_catalog.pg_reload_conf()" > /dev/null
		settled=0
	fi
	if [ "$recovering" = 1 ]; then
		mark primary
		if [ "$(sql -c "select pg_catalog.pg_promote(true)")" != t ]; then
			echo "lazycloud: the standby did not finish its promotion" >&2
			exit 1
		fi
		settled=0
	fi
	if [ "$settled" = 1 ] && [ -n "$names" ] && [ ! -s ` + postgresBarrier + ` ]; then
		synced=$(sql -c "select count(*) from pg_catalog.pg_stat_replication where application_name = '$names' and sync_state = 'sync'")
		if [ "$synced" -gt 0 ]; then
			sql -c CHECKPOINT -c "select pg_catalog.pg_current_wal_lsn()" > ` + postgresBarrier + `.new
			mv -f ` + postgresBarrier + `.new ` + postgresBarrier + `
		fi
	fi
	credentials
fi
if [ "$(cat "$marker" 2> /dev/null)" != "$role $epoch" ]; then
	mark "$role"
fi
`

const postgresCredentials = `admin() {
	local db=$1
	shift
	PGDATABASE="$db" PGCONNECT_TIMEOUT=3 \
		psql -XAtqw -v ON_ERROR_STOP=1 -h ` + postgresSocket + ` -p @PORT@ -U ` + engineUser + ` "$@"
}

connections() {
	admin ` + platformDatabase + ` -c "do \$c\$ begin execute pg_catalog.format('alter database %I allow_connections $2', (select datname from pg_catalog.pg_database where oid = $1)); end \$c\$" > /dev/null
}

credentials() {
	local name access verifier id values= out gone ident literal dbs oid hex allowed db wanted
	local pattern='^[A-Za-z0-9+/=:$-]+$'
	while read -r name access verifier id; do
		[ -n "$name" ] || continue
		if [[ ! "$name" =~ ^[a-z][a-z0-9_]*$ ]] || [[ ! "$access" =~ ^(admin|read_write|read_only)$ ]] || [[ ! "$verifier" =~ $pattern ]] || [[ ! "$id" =~ ^[0-9a-f-]+$ ]]; then
			echo "lazycloud: a credential is malformed" >&2
			return 1
		fi
		values="${values:+$values, }('$name', '$access', '$verifier', '$id')"
	done <<< "$credentials"
	if [ -z "$values" ]; then
		echo "lazycloud: no credentials were given" >&2
		return 1
	fi
	wanted="create temp table wanted (name text primary key, access text not null, verifier text not null, id text not null);
insert into wanted values $values;
create temp view managed as
	select r.rolname as name, pg_catalog.shobj_description(r.oid, 'pg_authid') as id
	from pg_catalog.pg_auth_members m join pg_catalog.pg_roles g on g.oid = m.roleid join pg_catalog.pg_roles r on r.oid = m.member
	where g.rolname = '` + managedRole + `';
create temp view held as
	select g.rolname as role, r.rolname as name
	from pg_catalog.pg_auth_members m join pg_catalog.pg_roles g on g.oid = m.roleid join pg_catalog.pg_roles r on r.oid = m.member
	where g.rolname in ('pg_read_all_data', 'pg_write_all_data', 'postgres');
create temp view allowed (role, access) as
	values ('pg_read_all_data', 'read_only'), ('pg_read_all_data', 'read_write'), ('pg_write_all_data', 'read_write'), ('postgres', 'admin');"
	out=$(admin ` + platformDatabase + ` <<SQL
$wanted
select 'credential_failed=' || w.name from wanted w
	where w.name <> 'postgres' and exists (select from pg_catalog.pg_roles r where r.rolname = w.name) and w.name not in (select name from managed);
select 'gone=' || pg_catalog.format('%I|%L', m.name, m.name) from managed m
	where not exists (select from wanted w where w.name = m.name and w.id = m.id);
SQL
) || return 1
	grep '^credential_failed=' <<< "$out" || true
	gone=$(sed -n 's/^gone=//p' <<< "$out")
	if [ -n "$gone" ]; then
		dbs=$(admin ` + platformDatabase + ` -c "select oid, pg_catalog.encode(pg_catalog.convert_to(datname, 'UTF8'), 'hex'), datallowconn from pg_catalog.pg_database where datname not in ('template0', '` + platformDatabase + `') and datconnlimit <> -2")
		while IFS='|' read -r ident literal; do
			admin ` + platformDatabase + ` -c "alter role $ident nologin" -c "select pg_catalog.pg_terminate_backend(pid) from pg_catalog.pg_stat_activity where usename = $literal" > /dev/null
			while IFS='|' read -r oid hex allowed; do
				[ -n "$oid" ] || continue
				printf -v db '%b' "$(sed 's/../\\x&/g' <<< "$hex")"
				[ "$allowed" = t ] || connections "$oid" true
				admin "$db" -c "reassign owned by $ident to postgres" -c "drop owned by $ident" > /dev/null
				[ "$allowed" = t ] || connections "$oid" false
			done <<< "$dbs"
			admin ` + platformDatabase + ` -c "drop role $ident" > /dev/null
		done <<< "$gone"
	fi
	admin ` + platformDatabase + ` > /dev/null <<SQL || return 1
$wanted
select pg_catalog.format('create role %I login in role ` + managedRole + `', w.name) from wanted w
	where not exists (select from pg_catalog.pg_roles r where r.rolname = w.name) \gexec
select pg_catalog.format('comment on role %I is %L', w.name, w.id) from wanted w join managed m on m.name = w.name
	where m.id is distinct from w.id \gexec
select pg_catalog.format('alter role %I with login nosuperuser noreplication nobypassrls %s password %L', w.name,
	case when w.name = 'postgres' then 'createdb createrole' else 'nocreatedb nocreaterole' end, w.verifier)
	from wanted w where w.name = 'postgres' or w.name in (select name from managed) \gexec
select pg_catalog.format('alter role %I reset role', w.name) from wanted w
	where w.access <> 'admin' and w.name in (select name from managed) \gexec
select pg_catalog.format('revoke %I from %I', h.role, w.name) from wanted w join held h on h.name = w.name
	where w.name in (select name from managed) and (h.role, w.access) not in (select role, access from allowed) \gexec
select pg_catalog.format('grant %I to %I', a.role, w.name) from wanted w join allowed a on a.access = w.access
	where w.name in (select name from managed) and (a.role, w.name) not in (select role, name from held) \gexec
select pg_catalog.format('alter role %I set role postgres', w.name) from wanted w
	where w.access = 'admin' and w.name in (select name from managed) \gexec
SQL
	echo credentials_applied=1
}
`

const valkeyCLI = `cli() {
	printf '%s\n' "$password" | valkey-cli --askpass -e --user ` + engineUser + ` -h 127.0.0.1 -p @PORT@ "$@"
}
`

const valkeyStatus = valkeyCLI + `cli info replication memory | tr -d '\r' |
	awk -F: -v directed="${LAZYCLOUD_DATABASE_ROLE:-}" '
$1 == "role" { role = $2 == "master" ? "primary" : "standby" }
$1 == "used_memory" { used = $2 }
$1 == "master_link_status" { connected = $2 == "up" }
$1 == "master_repl_offset" { written = $2 }
$1 ~ /^slave[0-9]+$/ && /state=online/ {
	connected = 1
	n = split($0, fields, ",")
	for (i = 1; i <= n; i++) {
		if (split(fields[i], pair, "=") == 2 && pair[1] == "offset" && pair[2] > replicated) replicated = pair[2]
	}
}
END {
	if (role == "") exit 1
	lag = role == "primary" && connected && written > replicated ? written - replicated : 0
	printf "role=%s\npeer_connected=%d\npeer_sync=0\nlag_bytes=%d\napply=%d\nmemory_used_bytes=%.0f\n", role, connected, lag, role != directed, used
}'
`

const valkeyApply = `set -eu
: "${password:?the password the node signs in with is not set}"
` + valkeyCLI + valkeyPermissions + `
case "${LAZYCLOUD_DATABASE_ROLE:?the database role is not set}" in
primary) cli replicaof no one > /dev/null ;;
standby)
	primary_host="${LAZYCLOUD_DATABASE_PRIMARY_HOST:?the host of the primary is not set}"
	primary_port="${LAZYCLOUD_DATABASE_PRIMARY_PORT:?the port of the primary is not set}"
	cli config set masteruser ` + replicationUser + ` > /dev/null
	set_masterauth="config set masterauth ${replication:?the replication password is not set}"
	if [ "$(printf '%s\n' "$password" "$set_masterauth" | valkey-cli --askpass --user ` + engineUser + ` -h 127.0.0.1 -p @PORT@)" != OK ]; then
		echo "lazycloud: the engine refused the replication password" >&2
		exit 1
	fi
	cli replicaof "$primary_host" "$primary_port" > /dev/null
	;;
esac
touch ` + valkeyUsers + `
users=$(cli acl users)
kept=
while read -r name access verifier _; do
	[ -n "$name" ] || continue
	if [ "$name" != default ] && printf '%s\n' "$users" | grep -qx "$name" && ! grep -qx "$name" ` + valkeyUsers + `; then
		echo "credential_failed=$name"
		continue
	fi
	cli acl setuser "$name" reset on "$verifier" '~*' '&*' $(permissions "$access") > /dev/null
	if [ "$name" != default ]; then
		kept="$kept$name
"
	fi
done <<CREDENTIALS
$credentials
CREDENTIALS
while read -r name; do
	if [ -n "$name" ] && ! printf '%s' "$kept" | grep -qx "$name"; then
		cli acl deluser "$name" > /dev/null
	fi
done < ` + valkeyUsers + `
printf '%s' "$kept" > ` + valkeyUsers + `
if [ -n "$credentials" ]; then
	echo credentials_applied=1
fi
`

const valkeyPermissions = `permissions() {
	case "$1" in
	admin) echo "+@all -@dangerous +flushdb +flushall +keys +info +sort +sort_ro +swapdb +lastsave +role +slowlog|get +slowlog|len +latency|latest +latency|history +client|list" ;;
	read_write) echo "+@all -@admin -@dangerous" ;;
	read_only) echo "+@read +@connection" ;;
	*)
		echo "lazycloud: unknown access $1" >&2
		return 1
		;;
	esac
}`

type engine struct {
	name       apitypes.DatabaseEngine
	port       int
	major      int32
	image      string
	stopSignal string
	probe      string
	shell      string
	status     string
	apply      string
	owner      string
	// upgrades keeps the version's programs on the volume for the next one.
	upgrades bool
}

// EngineImages pins each engine's images by major version, the one new
// databases run first.
type EngineImages map[apitypes.DatabaseEngine][]string

func pinnedImages() EngineImages {
	return EngineImages{
		apitypes.Postgres: platformimages.PostgresImages(),
		apitypes.Valkey:   platformimages.ValkeyImages(),
	}
}

func engineNames() []apitypes.DatabaseEngine {
	return []apitypes.DatabaseEngine{apitypes.Postgres, apitypes.Valkey}
}

func (images EngineImages) newest(name apitypes.DatabaseEngine) (engine, error) {
	e, err := engineNamed(name)
	if err != nil {
		return engine{}, err
	}
	e.image, e.major = images[name][0], platformimages.Major(images[name][0])
	return e, nil
}

// ErrNoEngineImage means the platform pins no image of that major version
// of the engine, so a database of it cannot start.
var ErrNoEngineImage = errors.New("the platform runs no image of that version of the engine")

func (images EngineImages) at(name apitypes.DatabaseEngine, major int32) (engine, error) {
	e, err := engineNamed(name)
	if err != nil {
		return engine{}, err
	}
	for _, image := range images[name] {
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
			name: name, port: postgresPort, stopSignal: "INT",
			shell: "bash", status: postgresStatus, apply: postgresApply, owner: "postgres",
			probe: `
pg_isready -q -h 127.0.0.1 -p @PORT@
case $? in
0) : > ` + postgresAccepted + ` ;;
1) [ -e ` + postgresAccepted + ` ] || [ -e ` + postgresStandby + ` ] ;;
2) [ -e ` + postgresSeeding + ` ] ;;
*) false ;;
esac`,
		}, nil
	case apitypes.Valkey:
		return engine{
			name: name, port: valkeyPort, stopSignal: "TERM",
			shell: "sh", status: valkeyStatus, apply: valkeyApply, owner: "default",
			probe: `
case "$(VALKEYCLI_AUTH=` + probeUser + ` valkey-cli --user ` + probeUser + ` -h 127.0.0.1 -p @PORT@ ping 2> /dev/null)" in
PONG) : > ` + valkeyAnswered + ` ;;
LOADING*) [ -e ` + valkeyAnswered + ` ] || [ -e ` + valkeyStandby + ` ] ;;
*) false ;;
esac`,
		}, nil
	}
	return engine{}, apitypes.Invalid("unknown database engine %q", name)
}

type Runtime struct {
	Image       string
	StopSignal  string
	Probe       []string
	Status      []string
	Apply       []string
	EngineUID   uint32
	PlatformUID uint32
}

func RuntimeOf(name apitypes.DatabaseEngine, major int32, port int, engineUID uint32) (Runtime, error) {
	e, err := pinnedImages().at(name, major)
	if err != nil {
		return Runtime{}, err
	}
	return e.runtime(port, engineUID), nil
}

func (e engine) runtime(port int, engineUID uint32) Runtime {
	replace := strings.NewReplacer("@PORT@", strconv.Itoa(port), "@MOUNT@", VolumeMount)
	command := func(shell, script string) []string {
		return []string{shell, "-c", readStdin + replace.Replace(script)}
	}
	return Runtime{
		Image: e.image, StopSignal: e.stopSignal,
		Probe: command("sh", e.probe), Status: command(e.shell, e.status), Apply: command(e.shell, e.apply),
		EngineUID: engineUID, PlatformUID: PlatformUID,
	}
}

func (e engine) start(durable bool) []string {
	replace := []string{"@MOUNT@", VolumeMount, "@PORT@", strconv.Itoa(e.port), "@MAJOR@", strconv.Itoa(int(e.major)), "@UNCONVERTED@", strconv.Itoa(unconvertedExit), "@UPGRADES@", "0"}
	if e.upgrades {
		replace[len(replace)-1] = "1"
	}
	if e.name == apitypes.Postgres {
		return []string{e.shell, "-c", readStdin + strings.NewReplacer(replace...).Replace(postgresStart)}
	}
	persistence, percent := valkeyCache, valkeyCacheMemoryPercent
	if durable {
		persistence, percent = valkeyDurable, valkeyDurableMemoryPercent
	}
	script := strings.Replace(valkeyStart, "@PERSISTENCE@", persistence, 1)
	return []string{e.shell, "-c", readStdin + strings.NewReplacer(append(replace, "@MEMORY_PERCENT@", strconv.Itoa(percent))...).Replace(script)}
}

func hostOf(alias string) (string, error) {
	host, ok := execution.InternalName(control.DatabaseApp, alias)
	if !ok {
		return "", apitypes.Invalid("database name %q cannot be part of an address", alias)
	}
	return host, nil
}

// A Valkey URL names its user, the default one included: a client that is
// given an empty user sends it as one. A Postgres client names the host in
// its TLS handshake only when it asks for TLS, and the TCP edge routes by
// that name. Some Valkey clients send no name, so a public Valkey user also
// carries the host's label, which the edge strips as the client signs in.
func (e engine) url(host string, port int, user, password string, public bool) string {
	if e.name == apitypes.Postgres {
		query := ""
		if public {
			query = "?sslmode=require"
		}
		return fmt.Sprintf("postgresql://%s:%s@%s:%d/postgres%s", user, password, host, port, query)
	}
	scheme := "redis"
	if public {
		scheme = "rediss"
	}
	return fmt.Sprintf("%s://%s:%s@%s:%d/0", scheme, user, password, host, port)
}

func (e engine) spec(workload string, size billing.DatabaseSize, durable bool) apitypes.WorkloadSpec {
	command := e.start(durable)
	return apitypes.WorkloadSpec{
		Kind: apitypes.WorkloadKindPod, Name: workload,
		Resources:       apitypes.Resources{CpuMillis: int(size.CPUMillis), MemoryMib: int(size.MemoryBytes >> 20)},
		KeepWarmSeconds: new(-1),
		Pod: &apitypes.PodSpec{
			Kind: apitypes.PodKindDatabase, Command: &command, Ports: &map[string]int{string(e.name): e.port},
			Database: &apitypes.PodDatabase{Engine: e.name, Size: size.Name, Durable: durable},
		},
	}
}
