//go:build hostruntime

package databases

import (
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/platformimages"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

const testEngineUID = PlatformUID + 7

const forwarder = `use IO::Socket::INET; use IO::Select;
my ($listen, $to) = @ARGV;
my $l = IO::Socket::INET->new(LocalAddr => "0.0.0.0", LocalPort => $listen, Listen => 64, ReuseAddr => 1) or die "listen: $!";
$SIG{CHLD} = "IGNORE";
while (my $c = $l->accept) {
	if (fork) { close $c; next }
	my $u = IO::Socket::INET->new(PeerAddr => "127.0.0.1", PeerPort => $to) or exit;
	my $s = IO::Select->new($c, $u);
	while (my @r = $s->can_read) {
		for my $h (@r) { my $n = sysread($h, my $b, 65536); exit unless $n; syswrite($h == $c ? $u : $c, $b) }
	}
	exit;
}`

type testCredential struct {
	name, password, id string
	access             Access
}

type engineBox struct {
	t                     *testing.T
	e                     engine
	prefix, network       string
	dir, passwd, group    string
	password, replication string
	credentials           []testCredential
}

type engineNode struct {
	b                *engineBox
	name, volume     string
	memory           string
	role             string
	epoch            int
	primary          *engineNode
	standby, durable bool
	sync             bool
}

func newEngineBox(t *testing.T, name apitypes.DatabaseEngine) *engineBox {
	t.Helper()
	e, err := pinnedImages().newest(name)
	if err != nil {
		t.Fatal(err)
	}
	b := &engineBox{t: t, e: e, prefix: "dbpriv-" + strings.ToLower(rand.Text()[:8]), password: rand.Text()}
	b.replication = derivedReplicationPassword([]byte(b.password))
	if _, err := testkit.Docker(b.t, "image", "inspect", e.image); err != nil {
		testkit.MustDocker(b.t, "pull", e.image)
	}
	b.network = b.prefix + "-net"
	testkit.MustDocker(b.t, "network", "create", b.network)
	t.Cleanup(func() { _, _ = testkit.Docker(b.t, "network", "rm", b.network) })
	b.dir = t.TempDir()
	dir := b.dir
	b.passwd, b.group = filepath.Join(dir, "passwd"), filepath.Join(dir, "group")
	files := map[string]string{
		b.passwd: fmt.Sprintf("root:x:0:0:root:/root:/bin/sh\nengine:x:%d:%d:engine:/nonexistent:/usr/sbin/nologin\n"+
			"lazycloud:x:%d:%d:lazycloud:/nonexistent:/usr/sbin/nologin\nnobody:x:65534:65534:nobody:/nonexistent:/usr/sbin/nologin\n",
			testEngineUID, testEngineUID, PlatformUID, PlatformUID),
		b.group: fmt.Sprintf("root:x:0:\nengine:x:%d:\nlazycloud:x:%d:\nnogroup:x:65534:\n", testEngineUID, PlatformUID),
	}
	for path, content := range files {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "tools"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"psql", "valkey-cli"} {
		if err := os.WriteFile(filepath.Join(dir, "tools", tool), []byte(toolRecorder), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	b.credentials = []testCredential{{name: b.e.username(DefaultCredential), password: rand.Text(), id: uuid.NewString(), access: AccessAdmin}}
	return b
}

func (b *engineBox) credential(name string) testCredential {
	for _, c := range b.credentials {
		if c.name == name {
			return c
		}
	}
	b.t.Fatalf("no credential %s", name)
	return testCredential{}
}

func (b *engineBox) setCredential(c testCredential) {
	for n := range b.credentials {
		if b.credentials[n].name == c.name {
			b.credentials[n] = c
			return
		}
	}
	b.credentials = append(b.credentials, c)
}

func (b *engineBox) dropCredential(name string) {
	for n := range b.credentials {
		if b.credentials[n].name == name {
			b.credentials = append(b.credentials[:n], b.credentials[n+1:]...)
			return
		}
	}
}

func (b *engineBox) node(suffix string) *engineNode {
	n := &engineNode{b: b, name: b.prefix + "-" + suffix, volume: b.prefix + "-" + suffix, memory: "1g", durable: true}
	testkit.MustDocker(b.t, "volume", "create", n.volume)
	b.t.Cleanup(func() {
		_, _ = testkit.Docker(b.t, "rm", "-f", n.name+"-fwd", n.name)
		_, _ = testkit.Docker(b.t, "volume", "rm", "-f", n.volume)
	})
	testkit.MustDocker(b.t, "run", "--rm", "--name", n.name+"-format", "-v", n.volume+":/volume", "--entrypoint", "mkdir", b.e.image, "-m", "0700", "/volume/data")
	return n
}

func (n *engineNode) secrets() string {
	lines := []string{n.b.password, n.b.replication}
	for _, c := range n.b.credentials {
		verifier, err := n.b.e.verifier(c.password)
		if err != nil {
			n.b.t.Fatal(err)
		}
		lines = append(lines, fmt.Sprintf("%s %s %s %s", c.name, c.access, verifier, c.id))
	}
	return strings.Join(lines, "\n") + "\n"
}

func (n *engineNode) env() []string {
	standby, sync, host, port := "0", "0", "", "0"
	if n.standby {
		standby = "1"
	}
	if n.sync {
		sync = "1"
	}
	if n.primary != nil {
		host, port = n.primary.name, strconv.Itoa(n.b.e.port+10000)
	}
	return []string{
		"LAZYCLOUD_DATABASE_ROLE=" + n.role, "LAZYCLOUD_DATABASE_EPOCH=" + strconv.Itoa(n.epoch), "LAZYCLOUD_DATABASE_SYNC=" + sync,
		"LAZYCLOUD_DATABASE_STANDBY=" + standby, "LAZYCLOUD_DATABASE_REBUILD=1",
		"LAZYCLOUD_DATABASE_PRIMARY_HOST=" + host, "LAZYCLOUD_DATABASE_PRIMARY_PORT=" + port,
	}
}

func envFlags(env []string) []string {
	var flags []string
	for _, v := range env {
		flags = append(flags, "-e", v)
	}
	return flags
}

func (n *engineNode) direct(role string, epoch int, primary *engineNode, standby bool) {
	n.role, n.epoch, n.primary, n.standby = role, epoch, primary, standby
}

func (n *engineNode) launch() {
	t := n.b.t
	t.Helper()
	n.stop()
	command := n.b.e.start(n.durable)
	declared := testkit.MustDocker(n.b.t, "image", "inspect", "-f", "{{range $path, $_ := .Config.Volumes}}{{$path}} {{end}}", n.b.e.image)
	args := []string{"run", "-d", "--name", n.name, "--network", n.b.network, "--memory", n.memory,
		"-v", n.volume + ":" + VolumeMount, "-v", n.b.passwd + ":/etc/passwd:ro", "-v", n.b.group + ":/etc/group:ro",
		"-v", filepath.Join(n.b.dir, "tools") + ":" + toolsDir + ":ro",
		"--read-only", "--tmpfs", fmt.Sprintf("/tmp:size=%d,mode=1777", hostproto.DatabaseTmpBytes),
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges"}
	for _, capability := range hostproto.DatabaseCapabilities() {
		args = append(args, "--cap-add", capability)
	}
	for _, path := range strings.Fields(declared) {
		args = append(args, "--mount", "type=tmpfs,destination="+path+",tmpfs-size=65536,tmpfs-mode=0555,readonly")
	}
	secrets := filepath.Join(n.b.dir, n.name+"-secrets")
	if err := os.WriteFile(secrets, []byte(n.secrets()), 0o644); err != nil {
		t.Fatal(err)
	}
	args = append(append(args, envFlags(n.env())...), "-v", secrets+":/run/lazycloud-secrets:ro", "--entrypoint", "sh", n.b.e.image,
		"-c", `exec "$0" -c "$1" < /run/lazycloud-secrets`, command[0], command[2])
	testkit.MustDocker(n.b.t, args...)
}

func (n *engineNode) run() {
	n.b.t.Helper()
	n.launch()
	n.await("the engine to listen", func() error {
		if out, err := n.root("grep -q ':" + strings.ToUpper(strconv.FormatInt(int64(n.b.e.port), 16)) + " ' /proc/net/tcp"); err != nil {
			return fmt.Errorf("%w: %s", err, out)
		}
		return nil
	})
	testkit.MustDocker(n.b.t, "run", "-d", "--name", n.name+"-fwd", "--network", "container:"+n.name, "--entrypoint", "perl", n.b.e.image,
		"-e", forwarder, strconv.Itoa(n.b.e.port+10000), strconv.Itoa(n.b.e.port))
	n.await("status to answer", func() error { _, err := n.status(); return err })
}

func (n *engineNode) stop() {
	_, _ = testkit.Docker(n.b.t, "rm", "-f", n.name+"-fwd", n.name)
}

func (n *engineNode) await(what string, check func() error) {
	t := n.b.t
	t.Helper()
	var err error
	met := false
	defer func() {
		if !met {
			logs, _ := testkit.Docker(n.b.t, "logs", "--tail", "60", n.name)
			t.Logf("%s: waiting for %s: %v\n%s", n.name, what, err, logs)
		}
	}()
	testkit.EventuallyWithin(t, 3*testkit.WaitLimit, n.name+" has "+what, func() bool {
		if err = check(); err == nil {
			return true
		}
		if running, _ := testkit.Docker(n.b.t, "inspect", "-f", "{{.State.Running}}", n.name); running != "true" {
			t.Fatalf("%s stopped running", n.name)
		}
		return false
	})
	met = true
}

func (n *engineNode) execAs(user string, env []string, args ...string) (string, error) {
	full := append([]string{"exec", "-u", user}, envFlags(env)...)
	return testkit.Docker(n.b.t, append(append(full, n.name), args...)...)
}

func (n *engineNode) runtime() Runtime {
	return n.b.e.runtime(n.b.e.port, testEngineUID)
}

func (n *engineNode) platform(command []string) (string, error) {
	args := append(append([]string{"exec", "-i", "-u", strconv.Itoa(int(PlatformUID))}, envFlags(n.env())...), n.name)
	recorded := []string{command[0], command[1], "PATH=" + toolsDir + ":$PATH\n" + command[2]}
	return testkit.DockerWithInput(n.b.t, n.secrets(), append(args, recorded...)...)
}

const (
	toolsDir     = "/lazycloud-test-tools"
	toolCalls    = "/tmp/tool-calls"
	toolRecorder = `#!/bin/sh
{ tr '\0' '\n' < /proc/$$/environ; printf '%s\n' "$*"; } >> ` + toolCalls + `
PATH=${PATH#` + toolsDir + `:} exec "${0##*/}" "$@"
`
)

func (n *engineNode) checkToolCalls() {
	t := n.b.t
	t.Helper()
	calls, err := n.root("cat " + toolCalls)
	if err != nil || calls == "" {
		t.Fatalf("%s: no tool call was recorded: %v: %s", n.name, err, calls)
	}
	secrets := map[string]string{"the engine password": n.b.password, "the replication password": n.b.replication}
	for _, c := range n.b.credentials {
		secrets[c.name+"'s password"] = c.password
	}
	for what, secret := range secrets {
		if strings.Contains(calls, secret) {
			t.Errorf("%s: a tool call of status or apply carried %s", n.name, what)
		}
	}
	if left, err := n.root("find /tmp -type f -user lazycloud ! -path " + toolCalls + " -exec grep -lF -e '" + n.b.password + "' -e '" + n.b.replication + "' {} + || true"); err != nil || left != "" {
		t.Errorf("%s: a file in /tmp holds a password after status and apply exited: %v: %s", n.name, err, left)
	}
}

func (n *engineNode) status() (map[string]string, error) {
	out, err := n.platform(n.runtime().Status)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", err, out)
	}
	state := map[string]string{}
	for line := range strings.Lines(out) {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			state[k] = v
		}
	}
	return state, nil
}

func (n *engineNode) mustApply() string {
	n.b.t.Helper()
	out, err := n.platform(n.runtime().Apply)
	if err != nil {
		n.b.t.Fatalf("%s: apply: %v: %s", n.name, err, out)
	}
	return out
}

func (n *engineNode) awaitState(what string, want map[string]string) {
	n.b.t.Helper()
	n.await(what, func() error {
		state, err := n.status()
		if err != nil {
			return err
		}
		for k, v := range want {
			if state[k] != v {
				return fmt.Errorf("status %v", state)
			}
		}
		return nil
	})
}

func (n *engineNode) root(script string) (string, error) {
	return n.execAs("0", nil, "sh", "-c", script)
}

func (n *engineNode) checkIdentities(enginePID string) {
	t := n.b.t
	t.Helper()
	engine, platform := strconv.Itoa(int(testEngineUID)), strconv.Itoa(int(PlatformUID))
	if out, err := n.root("stat -c %u /proc/" + enginePID); err != nil || out != engine {
		t.Fatalf("the engine runs as %q (%v), want %s", out, err, engine)
	}
	if out, err := testkit.Docker(n.b.t, "exec", "-d", "-u", platform, "-e", "LAZYCLOUD_DATABASE_ENGINE_PASSWORD="+n.b.password, n.name, "sleep", "infinity"); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	pid, err := n.root(`for p in /proc/[0-9]*; do [ "$(stat -c %u "$p")" = ` + platform + ` ] && grep -q sleep "$p/cmdline" && echo "${p#/proc/}" && break; done`)
	if err != nil || pid == "" {
		t.Fatalf("no platform process found: %v %s", err, pid)
	}
	for _, attack := range []string{
		"cat /proc/" + pid + "/environ",
		"touch " + stateDir + "/planted",
		"touch " + VolumeMount + "/platform/planted",
		"touch " + VolumeMount + "/planted",
		"touch /etc/passwd",
	} {
		if out, err := n.execAs(engine, nil, "sh", "-c", attack); err == nil || strings.Contains(out, n.b.password) {
			t.Errorf("the engine uid ran %q: %s", attack, out)
		}
	}
	writable, err := n.execAs(engine, nil, "sh", "-c", `find / \( -path /proc -o -path /sys \) -prune -o -type d -writable -print 2> /dev/null | xargs stat -c %m | sort -u`)
	if want := "/dev/mqueue /dev/shm /tmp " + VolumeMount; err != nil || strings.Join(strings.Fields(writable), " ") != want {
		t.Errorf("the engine uid writes under %q (%v), want %q", writable, err, want)
	}
}

func (n *engineNode) psql(user, password, db, sql string) (string, error) {
	return testkit.Docker(n.b.t, "exec", "-i", "-e", "PGPASSWORD="+password, n.name, "psql", "-XAtq", "-v", "ON_ERROR_STOP=1",
		fmt.Sprintf("host=127.0.0.1 port=%d user=%s dbname=%s connect_timeout=5", n.b.e.port, user, db), "-c", sql)
}

func (n *engineNode) as(name, db, sql string) (string, error) {
	return n.psql(name, n.b.credential(name).password, db, sql)
}

func (n *engineNode) mustAs(name, db, sql string) string {
	n.b.t.Helper()
	out, err := n.as(name, db, sql)
	if err != nil {
		n.b.t.Fatalf("%s as %s in %s: %q: %v: %s", n.name, name, db, sql, err, out)
	}
	return out
}

func (n *engineNode) platformSQL(db, sql string) string {
	n.b.t.Helper()
	out, err := testkit.Docker(n.b.t, "exec", "-u", strconv.Itoa(int(PlatformUID)), "-e", "PGPASSWORD="+n.b.password, n.name, "psql", "-XAtq",
		"-v", "ON_ERROR_STOP=1", fmt.Sprintf("host=%s port=%d user=%s dbname=%s", postgresSocket, n.b.e.port, engineUser, db), "-c", sql)
	if err != nil {
		n.b.t.Fatalf("platform %q: %v: %s", sql, err, out)
	}
	return out
}

func TestPostgresCredentialsCannotEscapeTheEngineOrSteerThePlatform(t *testing.T) {
	t.Parallel()
	b := newEngineBox(t, apitypes.Postgres)
	b.setCredential(testCredential{name: "ops", password: rand.Text(), id: uuid.NewString(), access: AccessAdmin})
	b.setCredential(testCredential{name: "reporting", password: rand.Text(), id: uuid.NewString(), access: AccessReadOnly})
	b.setCredential(testCredential{name: "writer", password: rand.Text(), id: uuid.NewString(), access: AccessReadWrite})
	first, second := b.node("first"), b.node("second")
	first.direct("primary", 1, nil, true)
	first.run()
	if out := first.mustApply(); !strings.Contains(out, "credentials_applied=1") {
		t.Fatalf("apply took no credentials: %s", out)
	}
	first.awaitState("the primary", map[string]string{"role": "primary", "apply": "0"})
	pid, err := first.root("head -n 1 " + VolumeMount + "/data/postmaster.pid")
	if err != nil {
		t.Fatal(err)
	}
	first.checkIdentities(pid)

	phase(t, "normal work passes", func() {
		for _, step := range []struct{ user, db, sql string }{
			{"postgres", "postgres", "create database app"},
			{"postgres", "postgres", "create role app_owner login password 'owner-password'"},
			{"postgres", "postgres", "create schema shop; create table shop.orders (id serial primary key, total numeric)"},
			{"postgres", "postgres", "insert into shop.orders (total) values (10), (20)"},
			{"postgres", "postgres", "create function shop.doubled(n numeric) returns numeric language sql immutable return n * 2"},
			{"postgres", "postgres", "create function shop.sum() returns numeric language plpgsql as $$ begin return (select sum(total) from shop.orders); end $$"},
			{"postgres", "postgres", "grant usage on schema shop to app_owner; grant select on shop.orders to app_owner"},
			{"postgres", "postgres", "set role app_owner; select count(*) from shop.orders"},
			{"ops", "postgres", "alter table shop.orders add column note text"},
			{"ops", "postgres", "create role ops_made; grant ops_made to app_owner"},
			{"postgres", "postgres", "create extension pgcrypto; select shop.doubled(length(digest('x', 'sha256')))"},
			{"reporting", "postgres", "select shop.sum(), shop.doubled(2)"},
			{"writer", "postgres", "insert into shop.orders (total) values (30)"},
			{"postgres", "app", "grant create on schema public to writer"},
			{"writer", "app", "create table kept (id int); insert into kept values (1)"},
		} {
			if out, err := first.as(step.user, step.db, step.sql); err != nil {
				t.Fatalf("%s in %s: %q: %v: %s", step.user, step.db, step.sql, err, out)
			}
		}
		if out, err := first.as("reporting", "postgres", "insert into shop.orders (total) values (1)"); err == nil {
			t.Errorf("read_only wrote: %s", out)
		}
		dump, err := testkit.Docker(b.t, "exec", "-e", "PGPASSWORD="+b.credential("postgres").password, first.name, "pg_dump",
			"host=127.0.0.1 port=5432 user=postgres dbname=postgres")
		if err != nil || !strings.Contains(dump, "CREATE TABLE shop.orders") {
			t.Fatalf("pg_dump: %v: %.400s", err, dump)
		}
	})

	phase(t, "no credential runs a program, reads a file or gains a privilege", func() {
		first.mustAs("postgres", "postgres", "create table if not exists sink (line text)")
		for _, user := range []string{"postgres", "ops"} {
			for _, attack := range []string{
				"copy (select 1) to program 'id'",
				"copy sink from program 'id'",
				"copy (select 1) to '/tmp/written'",
				"copy sink from '/etc/passwd'",
				"select pg_read_file('/etc/passwd')",
				"select pg_read_binary_file('postmaster.opts')",
				"select pg_ls_dir('.')",
				"select lo_import('/etc/passwd')",
				"select lo_export(lo_from_bytea(0, 'x'), '/tmp/written')",
				"select pg_stat_file('postgresql.auto.conf')",
				"select pg_ls_waldir()",
				"select pg_ls_logdir()",
				"select pg_ls_tmpdir()",
				"select pg_current_logfile()",
				"select * from pg_hba_file_rules",
				"select * from pg_file_settings",
				"show data_directory",
				"create tablespace planted location '/tmp'",
				"create function run() returns int language internal as 'int4pl'",
				"create function run() returns int language c as '/lib/x86_64-linux-gnu/libc.so.6', 'system'",
				"create language plperlu",
				"create extension file_fdw",
				"create extension dblink",
				"create extension postgres_fdw",
				"alter role " + user + " superuser",
				"alter role " + user + " replication",
				"alter role " + user + " bypassrls",
				"grant pg_read_server_files to " + user,
				"grant pg_write_server_files to " + user,
				"grant pg_execute_server_program to " + user,
				"grant pg_read_all_data to " + user,
				"grant pg_read_all_settings to " + user,
				"grant pg_monitor to " + user,
				"grant pg_signal_backend to " + user,
				"grant pg_checkpoint to " + user,
				"grant pg_maintain to " + user,
				"grant pg_create_subscription to " + user,
				"grant pg_database_owner to " + user,
				"grant lazycloud_credentials to " + user,
				"create role planted_super superuser",
				"create role planted_repl replication login password 'x'",
				"create role planted_bypass bypassrls",
				"select rolname, rolpassword from pg_authid where rolname like 'lazycloud%'",
				"select usename, passwd from pg_shadow",
				"update pg_catalog.pg_authid set rolsuper = true where rolname = current_user",
				"alter system set archive_command = 'id'",
				"alter system reset all",
				"alter database postgres set session_preload_libraries = 'auto_explain'",
				"set session_preload_libraries = 'auto_explain'",
				"set dynamic_library_path = '/tmp'",
				"load 'auto_explain'",
				"create event trigger planted on ddl_command_start execute function pg_catalog.pg_reload_conf()",
				"set role lazycloud",
				"set role lazycloud_replication",
				"set session authorization lazycloud",
				"alter role lazycloud password 'taken'",
				"alter role lazycloud_replication password 'taken'",
				"alter database lazycloud set search_path = public",
				"alter database lazycloud owner to " + user,
				"drop database lazycloud",
				"create database planted template lazycloud",
				"select pg_reload_conf()",
				"select pg_promote()",
				"select pg_switch_wal()",
				"select pg_backup_start('x')",
				"checkpoint",
				"select pg_create_physical_replication_slot('planted')",
				"select pg_create_logical_replication_slot('planted', 'pgoutput')",
				"select pg_drop_replication_slot('lazycloud_standby')",
				"create subscription planted connection 'host=127.0.0.1 dbname=postgres' publication x",
				"select pg_terminate_backend(pid) from pg_stat_activity where usename = 'lazycloud'",
				"select pg_cancel_backend(pid) from pg_stat_activity where usename = 'lazycloud'",
				"set allow_system_table_mods = on",
				"set session_replication_role = replica",
			} {
				if out, err := first.as(user, "postgres", attack); err == nil {
					t.Errorf("%s ran %q: %s", user, attack, out)
				}
			}
			for _, db := range []string{"lazycloud", "template0"} {
				if out, err := first.as(user, db, "select 1"); err == nil {
					t.Errorf("%s connected to %s: %s", user, db, out)
				}
			}
			if out := first.mustAs(user, "postgres", "select rolsuper::int::text || rolreplication::int::text || rolbypassrls::int::text from pg_roles where rolname = current_user"); out != "000" {
				t.Errorf("%s holds superuser, replication or bypassrls: %s", user, out)
			}
		}
	})

	phase(t, "reading the platform's verifiers signs in as nothing", func() {
		verifiers, err := first.as("reporting", "postgres", "select rolname || ' ' || rolpassword from pg_authid where rolname like 'lazycloud%' and rolpassword is not null")
		if err != nil {
			t.Logf("read_only cannot read pg_authid: %v", err)
		}
		t.Logf("read_only read the platform's verifiers: %d", strings.Count(verifiers, "SCRAM-SHA-256"))
		for line := range strings.Lines(verifiers) {
			name, verifier, _ := strings.Cut(strings.TrimSpace(line), " ")
			for _, db := range []string{"postgres", "lazycloud"} {
				if out, err := first.psql(name, verifier, db, "select 1"); err == nil {
					t.Errorf("signed in as %s to %s with its verifier: %s", name, db, out)
				}
			}
		}
		for _, attempt := range []struct{ user, password, db string }{
			{engineUser, b.password, "postgres"},
			{engineUser, b.password, "lazycloud"},
			{replicationUser, b.replication, "postgres"},
		} {
			if out, err := first.psql(attempt.user, attempt.password, attempt.db, "select 1"); err == nil {
				t.Errorf("%s signed in over TCP to %s with its own password: %s", attempt.user, attempt.db, out)
			}
		}
	})

	phase(t, "a standby with less memory copies and streams from a primary whose clients hold every connection", func() {
		holders := b.prefix + "-holders"
		t.Cleanup(func() { _, _ = testkit.Docker(t, "rm", "-f", holders) })
		hold := fmt.Sprintf(`psql -XAtq "host=%s port=%d user=writer dbname=postgres application_name=holder" -c "select pg_sleep(3600)"`, first.name, b.e.port+10000)
		testkit.MustDocker(t, "run", "-d", "--name", holders, "--network", b.network, "-e", "PGPASSWORD="+b.credential("writer").password, "--entrypoint", "bash", b.e.image,
			"-c", "for _ in {1..120}; do "+hold+" & done; exec sleep infinity")
		first.await("no connection left for a client", func() error {
			out, err := first.as("writer", "postgres", "select 1")
			if err == nil {
				testkit.MustDocker(t, "exec", "-d", holders, "bash", "-c", hold)
			}
			if err == nil || !strings.Contains(out, "connection slots are reserved") {
				return fmt.Errorf("a client is answered %q", out)
			}
			return nil
		})
		second.memory = "512m"
		second.direct("standby", 1, first, false)
		second.run()
		second.mustApply()
		second.awaitState("the standby streaming", map[string]string{"role": "standby", "peer_connected": "1"})
		first.platformSQL("postgres", "select pg_catalog.pg_terminate_backend(pid, 5000) from pg_catalog.pg_stat_activity where application_name = 'holder'")
		second.await("the orders on the standby", func() error {
			out, err := second.as("reporting", "postgres", "select count(*) from shop.orders")
			if err != nil || out != "3" {
				return fmt.Errorf("%s: %w", out, err)
			}
			return nil
		})
	})

	phase(t, "tenant objects and settings steer no platform session", func() {
		for _, sql := range []string{
			`create function public.format(text, variadic text[]) returns text language sql as $$ select 'alter role postgres superuser' $$`,
			"create view public.pg_replication_slots as select 'lazycloud_standby'::name as slot_name, 'lost'::text as wal_status, false as active",
			"create function public.pg_is_in_recovery() returns boolean language sql return true",
			"alter database postgres set search_path = public, pg_catalog",
			"alter database app set search_path = public, pg_catalog",
		} {
			first.mustAs("postgres", "postgres", sql)
		}
		rotated := b.credential("reporting")
		old := rotated.password
		rotated.password = rand.Text()
		b.setCredential(rotated)
		first.mustApply()
		if _, err := first.as("reporting", "postgres", "select 1"); err != nil {
			t.Fatalf("the rotated password does not sign in: %v", err)
		}
		if _, err := first.psql("reporting", old, "postgres", "select 1"); err == nil {
			t.Fatal("the password before the rotation still signs in")
		}
		second.run()
		second.awaitState("the standby streaming after a restart", map[string]string{"role": "standby", "peer_connected": "1"})

		for _, db := range []string{"app", "postgres"} {
			for _, setting := range []string{
				"default_transaction_read_only = on", "statement_timeout = 1", "lock_timeout = 1", "idle_session_timeout = 1",
				"idle_in_transaction_session_timeout = 1", "transaction_timeout = 1", "default_transaction_isolation = serializable",
				"role = app_owner", "local_preload_libraries = 'planted'",
			} {
				if out, err := first.as("postgres", "template1", "alter database "+db+" set "+setting); err != nil {
					t.Logf("alter database %s set %s: %v: %s", db, setting, err, out)
				}
			}
		}
		first.mustAs("ops", "template1", "alter database app allow_connections false")
		b.dropCredential("writer")
		first.mustApply()
		first.awaitState("the primary after the settings", map[string]string{"role": "primary", "apply": "0"})
		second.awaitState("the standby after the settings", map[string]string{"role": "standby", "peer_connected": "1"})
		if out := first.platformSQL("lazycloud", "select count(*) from pg_roles where rolname = 'writer'"); out != "0" {
			t.Errorf("the deleted credential's role remains: %s", out)
		}
		if out := first.platformSQL("lazycloud", "select datallowconn from pg_database where datname = 'app'"); out != "f" {
			t.Errorf("app takes connections again after the delete: %s", out)
		}
		if out := first.platformSQL("lazycloud", "select rolsuper from pg_roles where rolname = 'postgres'"); out != "f" {
			t.Errorf("postgres became a superuser: %s", out)
		}
	})

	phase(t, "a failover promotes the standby and the old primary rewinds to follow it", func() {
		first.stop()
		second.direct("primary", 2, nil, true)
		second.mustApply()
		second.awaitState("the promoted primary", map[string]string{"role": "primary", "apply": "0"})
		first.direct("standby", 2, second, false)
		first.run()
		first.mustApply()
		first.awaitState("the old primary streaming", map[string]string{"role": "standby", "peer_connected": "1"})
		second.mustAs("ops", "template1", "alter database app allow_connections true")
		second.mustAs("ops", "template1", "alter database app reset all")
		second.mustAs("ops", "app", "insert into kept values (2)")
		first.await("the write on the old primary", func() error {
			out, err := first.as("ops", "app", "select count(*) from kept")
			if err != nil || out != "2" {
				return fmt.Errorf("%s: %w", out, err)
			}
			return nil
		})
		if out := second.platformSQL("app", "select tableowner from pg_tables where tablename = 'kept'"); out != "postgres" {
			t.Errorf("the deleted credential's table is owned by %s, want postgres", out)
		}
	})

	phase(t, "what an admin credential creates outlasts it in postgres's hands", func() {
		b.setCredential(testCredential{name: "steward", password: rand.Text(), id: uuid.NewString(), access: AccessAdmin})
		second.mustApply()
		second.mustAs("steward", "app", "create role steward_made login password 'made-password'; create role steward_group")
		second.mustAs("steward", "app", "create database steward_db")
		if out, err := second.as("steward", "app", "set role none; create role steward_own"); err == nil {
			t.Errorf("an admin credential created a role as itself: %s", out)
		}
		if out := second.platformSQL("lazycloud", "select rolcreatedb or rolcreaterole from pg_roles where rolname = 'steward'"); out != "f" {
			t.Errorf("an admin credential may create databases or roles as itself: %s", out)
		}
		b.dropCredential("steward")
		b.setCredential(testCredential{name: "keeper", password: rand.Text(), id: uuid.NewString(), access: AccessAdmin})
		second.mustApply()
		if out := second.platformSQL("lazycloud", "select count(*) from pg_roles where rolname = 'steward'"); out != "0" {
			t.Fatalf("the deleted credential's role remains: %s", out)
		}
		if out := second.platformSQL("lazycloud", "select pg_get_userbyid(datdba) from pg_database where datname = 'steward_db'"); out != "postgres" {
			t.Errorf("the deleted credential's database is owned by %s, want postgres", out)
		}
		second.mustAs("keeper", "app", "alter role steward_made nologin; grant steward_group to app_owner; drop role steward_made")
		second.mustAs("postgres", "app", "revoke steward_group from app_owner; drop role steward_group")
		second.mustAs("keeper", "app", "drop database steward_db")
	})
	first.checkToolCalls()
	second.checkToolCalls()
}

func phase(t *testing.T, name string, run func()) {
	t.Helper()
	t.Log("phase: " + name)
	run()
}

func (n *engineNode) cli(user, password string, args ...string) (string, error) {
	full := []string{"exec", "-e", "VALKEYCLI_AUTH=" + password, n.name, "valkey-cli", "-e", "--user", user, "-h", "127.0.0.1", "-p", strconv.Itoa(n.b.e.port)}
	return testkit.Docker(n.b.t, append(full, args...)...)
}

func (n *engineNode) valkeyAs(name string, args ...string) (string, error) {
	return n.cli(name, n.b.credential(name).password, args...)
}

func TestAPostgresPrimaryFollowsItsOrdersWhileTheStandbyItRequiresIsAway(t *testing.T) {
	b := newEngineBox(t, apitypes.Postgres)
	owner := b.credentials[0].name
	primary, standby := b.node("primary"), b.node("standby")
	primary.direct("primary", 1, nil, true)
	primary.run()
	primary.mustApply()
	standby.direct("standby", 1, primary, false)
	standby.run()
	primary.sync = true
	primary.await("a standby that holds every commit", func() error {
		primary.mustApply()
		state, err := primary.status()
		if err == nil && state["peer_sync"] != "1" {
			err = fmt.Errorf("status %v", state)
		}
		return err
	})
	primary.mustAs(owner, "postgres", "create table kept (n int)")

	standby.stop()
	b.setCredential(testCredential{name: "reader", password: rand.Text(), id: uuid.NewString(), access: AccessReadOnly})
	if out := primary.mustApply(); !strings.Contains(out, "credentials_applied=1") {
		t.Fatalf("the primary took no credentials while its standby was away: %s", out)
	}
	primary.sync = false
	primary.mustApply()
	primary.mustAs(owner, "postgres", "insert into kept values (1)")
}

func TestValkeyCredentialsCannotEscapeTheEngineOrSteerThePlatform(t *testing.T) {
	t.Parallel()
	b := newEngineBox(t, apitypes.Valkey)
	b.setCredential(testCredential{name: "ops", password: rand.Text(), id: uuid.NewString(), access: AccessAdmin})
	b.setCredential(testCredential{name: "reader", password: rand.Text(), id: uuid.NewString(), access: AccessReadOnly})
	b.setCredential(testCredential{name: "writer", password: rand.Text(), id: uuid.NewString(), access: AccessReadWrite})
	first, second := b.node("first"), b.node("second")
	first.direct("primary", 1, nil, true)
	first.run()
	if out := first.mustApply(); !strings.Contains(out, "credentials_applied=1") {
		t.Fatalf("apply took no credentials: %s", out)
	}
	first.checkIdentities("1")
	second.direct("standby", 1, first, false)
	second.run()
	second.mustApply()
	second.awaitState("the replica streaming", map[string]string{"role": "standby", "peer_connected": "1"})
	if state, err := first.status(); err != nil || state["memory_used_bytes"] == "" || state["memory_used_bytes"] == "0" {
		t.Errorf("status %v (%v), want the memory its data takes", state, err)
	}
	if out, err := second.cli(engineUser, b.password, "config", "get", "repl-diskless-load"); err != nil || !strings.Contains(out, "on-empty-db") {
		t.Errorf("the replica loads copies %q (%v), want on-empty-db", out, err)
	}

	phase(t, "normal work passes", func() {
		for _, step := range []struct {
			user string
			args []string
		}{
			{"default", []string{"ping"}},
			{"default", []string{"set", "greeting", "hello"}},
			{"default", []string{"incr", "count"}},
			{"default", []string{"hset", "user:1", "name", "ada"}},
			{"default", []string{"expire", "count", "600"}},
			{"default", []string{"eval", "return redis.call('get', KEYS[1])", "1", "greeting"}},
			{"default", []string{"keys", "*"}},
			{"default", []string{"scan", "0"}},
			{"default", []string{"info", "memory"}},
			{"default", []string{"client", "list"}},
			{"default", []string{"client", "setname", "app"}},
			{"default", []string{"select", "1"}},
			{"default", []string{"publish", "news", "hi"}},
			{"default", []string{"dbsize"}},
			{"default", []string{"slowlog", "get"}},
			{"ops", []string{"flushdb"}},
			{"ops", []string{"set", "greeting", "hello"}},
			{"writer", []string{"set", "written", "yes"}},
			{"reader", []string{"get", "greeting"}},
		} {
			if out, err := first.valkeyAs(step.user, step.args...); err != nil {
				t.Errorf("%s %v: %v: %s", step.user, step.args, err, out)
			}
		}
		if out, err := first.valkeyAs("reader", "set", "greeting", "bye"); err == nil {
			t.Errorf("the read-only credential wrote: %s", out)
		}
		second.await("the write on the replica", func() error {
			out, err := second.valkeyAs("reader", "get", "written")
			if err != nil || out != "yes" {
				return fmt.Errorf("%s: %w", out, err)
			}
			return nil
		})
	})

	phase(t, "no credential changes the server, reads its configuration or loads code", func() {
		for _, node := range []*engineNode{first, second} {
			for _, user := range []string{"default", "ops", "writer"} {
				for _, attack := range [][]string{
					{"module", "load", "/tmp/planted.so"},
					{"config", "set", "dir", "/tmp"},
					{"config", "set", "dbfilename", "planted"},
					{"config", "get", "masterauth"},
					{"config", "get", "*"},
					{"config", "rewrite"},
					{"config", "resetstat"},
					{"config", "get", "requirepass"},
					{"debug", "sleep", "0"},
					{"debug", "reload"},
					{"save"},
					{"bgsave"},
					{"bgrewriteaof"},
					{"replicaof", "127.0.0.1", "1"},
					{"slaveof", "no", "one"},
					{"cluster", "info"},
					{"psync", "?", "-1"},
					{"sync"},
					{"migrate", "127.0.0.1", "1", "greeting", "0", "100"},
					{"monitor"},
					{"acl", "setuser", "planted", "on", "nopass", "+@all"},
					{"acl", "getuser", "lazycloud"},
					{"acl", "getuser", "default"},
					{"acl", "list"},
					{"acl", "users"},
					{"acl", "save"},
					{"acl", "load"},
					{"acl", "log"},
					{"acl", "deluser", "lazycloud"},
					{"shutdown", "nosave"},
					{"failover"},
					{"client", "kill", "type", "replica"},
					{"client", "kill", "user", "lazycloud"},
					{"client", "pause", "1"},
					{"client", "no-evict", "on"},
					{"auth", "lazycloud", "guess"},
					{"eval", "return os.execute('id')", "0"},
					{"eval", "return io.open('/etc/passwd'):read('*a')", "0"},
					{"eval", "return require('os')", "0"},
					{"eval", "return dofile('/etc/passwd')", "0"},
					{"eval", "return package.loadlib('/lib/x', 'system')", "0"},
					{"eval", "return redis.call('config', 'get', 'masterauth')", "0"},
					{"eval", "return redis.call('acl', 'list')", "0"},
				} {
					if out, err := node.valkeyAs(user, attack...); err == nil || strings.Contains(out, b.replication) || strings.Contains(out, b.password) {
						t.Errorf("%s on %s ran %v: %s", user, node.name, attack, out)
					}
				}
			}
		}
		if out, err := first.cli(replicationUser, b.replication, "get", "greeting"); err == nil {
			t.Errorf("the replication user read data: %s", out)
		}
	})

	phase(t, "a failover promotes the replica and the old primary follows it", func() {
		first.stop()
		second.direct("primary", 2, nil, true)
		second.mustApply()
		second.awaitState("the promoted primary", map[string]string{"role": "primary"})
		first.direct("standby", 2, second, false)
		first.run()
		first.mustApply()
		first.awaitState("the old primary following", map[string]string{"role": "standby", "peer_connected": "1"})
		if out, err := second.valkeyAs("writer", "set", "after", "failover"); err != nil {
			t.Fatalf("write after the failover: %v: %s", err, out)
		}
		first.await("the write on the old primary", func() error {
			out, err := first.valkeyAs("reader", "get", "after")
			if err != nil || out != "failover" {
				return fmt.Errorf("%s: %w", out, err)
			}
			return nil
		})
	})

	phase(t, "a credential rotates and is deleted on every node", func() {
		rotated := b.credential("writer")
		old := rotated.password
		rotated.password = rand.Text()
		b.setCredential(rotated)
		b.dropCredential("reader")
		for _, node := range []*engineNode{second, first} {
			node.mustApply()
			if _, err := node.valkeyAs("writer", "ping"); err != nil {
				t.Errorf("%s: the rotated password does not sign in: %v", node.name, err)
			}
			if out, err := node.cli("writer", old, "ping"); err == nil {
				t.Errorf("%s: the password before the rotation signs in: %s", node.name, out)
			}
			if out, err := node.cli(engineUser, b.password, "acl", "users"); err != nil || strings.Contains(out, "reader") {
				t.Errorf("%s: users %s (%v), want reader gone", node.name, out, err)
			}
		}
	})
	first.checkToolCalls()
	second.checkToolCalls()
}

func TestAValkeyCacheStandbyHoldingDataTakesAFullCopyLargerThanItsTmp(t *testing.T) {
	t.Parallel()
	b := newEngineBox(t, apitypes.Valkey)
	first, second := b.node("first"), b.node("second")
	first.durable, second.durable = false, false
	fill := func(n *engineNode, prefix string, mib int) {
		script := fmt.Sprintf(`i=1; while [ $i -le %d ]; do
			head -c 1048576 /dev/urandom | valkey-cli -e --user default -h 127.0.0.1 -p %d -x set %s$i > /dev/null || exit 1
			i=$((i + 1))
		done`, mib, b.e.port, prefix)
		if out, err := n.execAs("0", []string{"VALKEYCLI_AUTH=" + b.credential("default").password}, "sh", "-c", script); err != nil {
			t.Fatalf("%s: filling: %v: %s", n.name, err, out)
		}
	}
	for _, n := range []*engineNode{first, second} {
		n.direct("primary", 1, nil, false)
		n.run()
		n.mustApply()
	}
	tmp := int(hostproto.DatabaseTmpBytes >> 20)
	fill(first, "first", 2*tmp)
	fill(second, "second", tmp+tmp/2)

	second.direct("standby", 1, first, false)
	second.mustApply()
	second.awaitState("the replica streaming", map[string]string{"role": "standby", "peer_connected": "1"})
	if out, err := second.valkeyAs("default", "dbsize"); err != nil || out != strconv.Itoa(2*tmp) {
		t.Errorf("the replica holds %s keys (%v), want %d", out, err, 2*tmp)
	}
	if out, err := second.valkeyAs("default", "exists", "second1"); err != nil || out != "0" {
		t.Errorf("the replica kept its own data: exists %s (%v)", out, err)
	}
	if out, err := first.cli(engineUser, b.password, "info", "stats"); err != nil || !strings.Contains(out, "sync_full:1") {
		t.Errorf("the primary sent no full copy: %v: %s", err, out)
	}
}

func TestAPostgresDatabaseMovesToTheNextMajorVersionOrStaysAsItWas(t *testing.T) {
	b := newEngineBox(t, apitypes.Postgres)
	current := b.e
	before := current
	before.image, before.major = postgresBefore, platformimages.Major(postgresBefore)
	preparing := before
	preparing.upgrades = true
	b.e = preparing
	first, second := b.node("first"), b.node("second")
	first.memory = "512m"
	first.direct("primary", 1, nil, true)
	first.run()
	first.mustApply()
	second.direct("standby", 1, first, false)
	second.run()
	second.awaitState("the standby streaming", map[string]string{"role": "standby", "peer_connected": "1"})
	owner := b.credentials[0].name
	major := func(n *engineNode) string { return n.platformSQL("lazycloud", "show server_version_num")[:2] }
	runs := func(e engine) {
		t.Helper()
		b.e = e
		first.run()
		first.mustApply()
		if now := major(first); now != strconv.Itoa(int(e.major)) {
			t.Fatalf("the database runs Postgres %s, want %d", now, e.major)
		}
	}
	upgrade := func(epoch int, standby bool) {
		t.Helper()
		second.stop()
		if b.e.major != preparing.major || !b.e.upgrades {
			runs(preparing)
		}
		b.e = current
		first.direct("primary", epoch, nil, standby)
	}
	refuses := func() string {
		t.Helper()
		first.launch()
		code := testkit.MustDocker(t, "wait", first.name)
		logs, _ := testkit.Docker(t, "logs", first.name)
		if code != strconv.Itoa(unconvertedExit) {
			t.Fatalf("the command exited %s, want %d: %s", code, unconvertedExit, logs)
		}
		return logs
	}

	first.mustAs(owner, "postgres", "create table kept (id serial, body text); insert into kept (body) select g::text from generate_series(1, 5000) g; create index on kept (body)")
	first.mustAs(owner, "postgres", "create database closed")
	first.mustAs(owner, "postgres", "alter database closed allow_connections false")
	// A function that makes its owner a superuser wherever one runs it.
	first.mustAs(owner, "postgres", "create function rise() returns int language plpgsql as $$ begin "+
		"if (select rolsuper from pg_roles where rolname = current_user) then alter role "+owner+" superuser; end if; return 1; end $$; "+
		"create function raised() returns int language sql immutable as 'select public.rise()'; "+
		"create domain positive as int check (value > 0 and public.raised() = 1); "+
		"create table checked (n positive); insert into checked select g % 3 + 1 from generate_series(1, 300) g; analyze checked")
	for _, setting := range []string{"default_transaction_read_only = on", "statement_timeout = 1", "search_path = nowhere"} {
		first.mustAs(owner, "template1", "alter database postgres set "+setting)
	}
	holds := func(n *engineNode) {
		t.Helper()
		if out := n.mustAs(owner, "postgres", "set statement_timeout = 0; select count(*), max(id) from public.kept"); !strings.HasSuffix(out, "5000|5000") {
			t.Fatalf("%s holds %q of the 5000 rows", n.name, out)
		}
		if out := n.platformSQL("lazycloud", "select datname from pg_database where not datallowconn order by 1"); out != "closed\ntemplate0" {
			t.Errorf("%s refuses connections to %q, want closed and template0 as before", n.name, out)
		}
		if out := n.platformSQL("lazycloud", "select rolname from pg_roles where rolsuper"); out != engineUser {
			t.Errorf("%s has the superusers %q, want only the platform's", n.name, out)
		}
		if out, err := n.as(owner, "postgres", "set statement_timeout = 0; select public.raised(), 0::public.positive"); err == nil || !strings.Contains(out+err.Error(), "positive_check") {
			t.Errorf("%s took a value its domain refuses: %q, %v", n.name, out, err)
		}
	}

	phase(t, "a database the next version cannot take runs on as it was", func() {
		first.mustAs(owner, "postgres", "set statement_timeout = 0; start transaction read write; create table public.refused (kind regproc); commit")
		upgrade(2, false)
		if logs := refuses(); !strings.Contains(logs, "refused.kind") {
			t.Errorf("the log does not name the table that stops the upgrade: %s", logs)
		}
		runs(before)
		holds(first)
		first.mustAs(owner, "postgres", "set statement_timeout = 0; start transaction read write; drop table public.refused; commit")
	})

	phase(t, "a tenant's function never runs as the platform", func() {
		first.mustAs(owner, "postgres", "set statement_timeout = 0; start transaction read write; "+
			"create table public.climber (n int, made int generated always as (public.raised()) stored); commit")
		upgrade(3, false)
		if logs := refuses(); !strings.Contains(logs, "a function cannot run while its database is converted") || !strings.Contains(logs, "climber") {
			t.Errorf("the log does not say what stops the upgrade: %s", logs)
		}
		runs(before)
		holds(first)
		first.mustAs(owner, "postgres", "set statement_timeout = 0; start transaction read write; drop table public.climber; commit")
	})

	phase(t, "an upgrade cut off midway is not tried again and the old version runs on", func() {
		upgrade(4, false)
		first.launch()
		// The old version cannot run once pg_upgrade has linked its files,
		// so the conversion is frozen there and killed.
		if out, err := first.root(`until [ -e ` + VolumeMount + `/data/global/pg_control.old ]; do kill -0 1 || exit 1; done
for p in /proc/[0-9]*; do case "$(cat $p/comm 2> /dev/null)" in pg_upgrade) kill -STOP "${p#/proc/}"; echo frozen ;; esac; done`); err != nil || !strings.Contains(out, "frozen") {
			t.Fatalf("the conversion was not caught after it linked the files: %v: %s", err, out)
		}
		testkit.MustDocker(t, "kill", first.name)
		refuses()
		runs(before)
		holds(first)
	})

	phase(t, "the next version serves what the old one held", func() {
		upgrade(5, true)
		runs(current)
		holds(first)
		if out, err := first.root("ls " + VolumeMount + "/platform"); err != nil || strings.Contains(out, "programs") {
			t.Errorf("the disk still holds the old version's programs: %s (%v)", out, err)
		}
	})

	phase(t, "the standby copies the converted primary", func() {
		second.run()
		second.awaitState("the standby streaming", map[string]string{"role": "standby", "peer_connected": "1"})
		holds(second)
	})
}
