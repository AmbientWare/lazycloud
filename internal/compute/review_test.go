package compute_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

func TestConnectionsCannotChooseExternalIDsOrShareRoles(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	o, _, _ := connectionFleet(t)
	alice, bob, carol := newUser(t, o.pool, "alice@example.com"), newUser(t, o.pool, "bob@example.com"), newUser(t, o.pool, "carol@example.com")
	role := "arn:aws:iam::222222222222:role/shared"
	for name, req := range map[string]compute.ConnectRequest{
		"a chosen external ID":       {AWSAccountID: "222222222222", RoleARN: role, ExternalID: strings.Repeat("x", 40)},
		"a role in another account":  {AWSAccountID: "111111111111", RoleARN: role},
		"the platform's own account": {AWSAccountID: "111122223333"},
	} {
		if _, err := o.compute.Connect(ctx, alice, req); apitypes.CodeOf(err) != apitypes.InvalidRequest {
			t.Errorf("%s: %v, want Invalid", name, err)
		}
	}
	if _, err := o.compute.Connect(ctx, alice, compute.ConnectRequest{AWSAccountID: "222222222222", RoleARN: role}); err != nil {
		t.Fatal(err)
	}
	if _, err := o.compute.Connect(ctx, bob, compute.ConnectRequest{AWSAccountID: "222222222222", RoleARN: role}); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("connect another account to the same role: %v, want Conflict", err)
	}
	if _, err := o.compute.Connect(ctx, alice, compute.ConnectRequest{AWSAccountID: "333333333333"}); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("connect a second AWS account: %v, want Conflict", err)
	}

	conn := connect(t, o, carol, "444444444444")
	if again := connect(t, o, carol, "444444444444"); again.ID != conn.ID || again.Pending.ID != conn.Pending.ID {
		t.Fatalf("repeat connect made %s/%s, want the unfinished setup %s/%s", again.ID, again.Pending.ID, conn.ID, conn.Pending.ID)
	}
	if removing, err := o.compute.Disconnect(ctx, carol); err != nil || removing == nil {
		t.Fatalf("disconnect: %+v %v, want the removal under way", removing, err)
	}
	if _, err := o.compute.Connect(ctx, carol, compute.ConnectRequest{AWSAccountID: "444444444444"}); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("connect while removing: %v, want Conflict", err)
	}
}

func TestABoughtHostThatCannotTakeItsContainerCoolsItsOffer(t *testing.T) {
	t.Parallel()
	o := newOwners(t, fleetConfig(compute.Fleet{}))
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	container := pendingContainer(t, o.pool, dev, newRelease(t, o.pool, dev, `{}`), 1000, gib)
	if result := planCapacity(t, o); result.Requested != 1 {
		t.Fatalf("first pass %+v, want one host", result)
	}
	bought := *capacityHost(t, o, container)
	first := dbtest.One[string](t, o.pool, "select region || '/' || instance_type || '/' || market from hosts where id = $1", bought)
	if result := planCapacity(t, o); result.Requested != 0 {
		t.Fatalf("pass while the host is on the way %+v, want nothing more bought", result)
	}
	dbtest.Exec(t, o.pool, `update hosts set phase = 'ready', state = 'online', last_seen_at = now() + interval '1 hour', token_hash = sha256('t'),
	                cpu_millis = 500, memory_bytes = 1 << 30 where id = $1`, bought)
	if result := planCapacity(t, o); result.Requested != 1 {
		t.Fatalf("pass after the host joined too small %+v, want another host", result)
	}
	second := dbtest.One[string](t, o.pool, "select h.region || '/' || h.instance_type || '/' || h.market from containers c join hosts h on h.id = c.capacity_host_id where c.id = $1", container)
	if second == first {
		t.Fatalf("bought %s again, want another offer once %s cooled down", second, first)
	}

	t.Run("a type whose hosts report less memory is not bought for work that needs the nominal size", func(t *testing.T) {
		t.Parallel()
		o := newOwners(t, fleetConfig(compute.Fleet{}))
		dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
		container := pendingContainer(t, o.pool, dev, newRelease(t, o.pool, dev, `{"placement": {"preemptible": false}}`), 1000, 4*gib)
		const boughtType = "select h.instance_type from containers c join hosts h on h.id = c.capacity_host_id where c.id = $1"
		planCapacity(t, o)
		nominal := dbtest.One[string](t, o.pool, boughtType, container)
		dbtest.Exec(t, o.pool, "update containers set capacity_host_id = null where id = $1", container)
		dbtest.Exec(t, o.pool, "delete from hosts")
		reported := fleetHost(t, o, compute.PhaseReady, nominal, "i-0000000000000fa01")
		dbtest.Exec(t, o.pool, "update hosts set memory_bytes = 3 * (1::bigint << 30), session_epoch = 1 where id = $1", uuid.UUID(reported))
		planCapacity(t, o)
		if again := dbtest.One[string](t, o.pool, boughtType, container); again == nominal {
			t.Fatalf("bought %s again, want a larger type than its hosts report", again)
		}
	})
}

func TestFleetConfigurationNeedsReachableEndpoints(t *testing.T) {
	t.Parallel()
	fleet := compute.Fleet{Regions: []string{"us-east-2"}, StorageRegion: "us-east-1"}
	for name, c := range map[string]compute.Config{
		"no storage region":    {InstallURL: "https://lazycloud.test", ServerAddress: "hosts.lazycloud.test:443", Fleet: compute.Fleet{Regions: []string{"us-east-2"}}},
		"no install URL":       {ServerAddress: "hosts.lazycloud.test:443", Fleet: fleet},
		"plain HTTP install":   {InstallURL: "http://lazycloud.test", ServerAddress: "hosts.lazycloud.test:443", Fleet: fleet},
		"loopback install":     {InstallURL: "https://127.0.0.1", ServerAddress: "hosts.lazycloud.test:443", Fleet: fleet},
		"no server address":    {InstallURL: "https://lazycloud.test", Fleet: fleet},
		"loopback server":      {InstallURL: "https://lazycloud.test", ServerAddress: "127.0.0.1:8081", Fleet: fleet},
		"plaintext to servers": {InstallURL: "https://lazycloud.test", ServerAddress: "hosts.lazycloud.test:443", ServerPlaintext: true, Fleet: fleet},
	} {
		if err := c.CheckFleet(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := (compute.Config{InstallURL: "https://lazycloud.test", ServerAddress: "hosts.lazycloud.test:443", Fleet: fleet}).CheckFleet(); err != nil {
		t.Fatalf("a reachable configuration: %v", err)
	}
	if err := (compute.Config{}).CheckFleet(); err != nil {
		t.Fatalf("a stack without a fleet: %v", err)
	}
}

func releaseArchive(t *testing.T, version, agent string) *bytes.Buffer {
	t.Helper()
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	for name, data := range map[string]string{hostproto.ReleaseVersionFile: version + "\n", "lazycloud-agent": agent} {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(tw.Close(), gz.Close()); err != nil {
		t.Fatal(err)
	}
	return &archive
}
