package hostsession_test

import (
	"context"
	"slices"
	"testing"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

func TestStartWaitsForTheManagedImageConversion(t *testing.T) {
	t.Parallel()
	h := start(t)
	host, ctx := h.enroll()
	recordManagedSource(t, h.pool, "3.11")
	dbtest.Exec(t, h.pool, `insert into platform_images (reference, architecture, lease_token, leased_until)
		values ($1, 'amd64', gen_random_uuid(), now() + interval '1 hour')`, managedSource("3.11"))
	_, container := h.startingWith(host, `{"runtime": "python", "handler": "reports:summarize", "image": {"python_version": "3.11"}}`)
	isStart := func(m *hostproto.ServerMessage) bool { return m.GetStart().GetContainerId() == container.String() }

	first, endFirst := context.WithCancel(ctx)
	defer endFirst()
	if slices.ContainsFunc(h.synced(host, commands(t, open(t, first, h.client))), isStart) {
		t.Fatal("the start was sent before its image was converted")
	}
	endFirst()
	in := commands(t, open(t, ctx, h.client))
	if slices.ContainsFunc(h.synced(host, in), isStart) {
		t.Fatal("the next session sent the start before its image was converted")
	}
	convertManagedImage(t, h.pool, "3.11")
	if image := next(t, in, isStart).GetStart().GetImage(); image != managedReference("3.11") {
		t.Fatalf("the start pulls %s, want %s", image, managedReference("3.11"))
	}
}

func (h *harness) synced(host compute.HostID, in <-chan *hostproto.ServerMessage) []*hostproto.ServerMessage {
	h.t.Helper()
	var seen []*hostproto.ServerMessage
	for range 2 {
		_, marker := h.startingWith(host, `{"runtime": "python", "handler": "reports:summarize", "image": {"python_version": "3.12"}}`)
		next(h.t, in, func(m *hostproto.ServerMessage) bool {
			seen = append(seen, m)
			return m.GetStart().GetContainerId() == marker.String()
		})
	}
	return seen
}
