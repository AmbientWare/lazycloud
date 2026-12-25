package observability_test

import (
	"errors"
	"log/slog"
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/observability"
)

func (f *fixture) claim(host compute.HostID, container execution.ContainerID) execution.ClaimedTask {
	f.t.Helper()
	listener := database.NewListener(f.pool, slog.New(slog.DiscardHandler), database.ChannelClaim)
	claimed, err := f.exec.ClaimTasks(f.t.Context(), listener, host, container, 1, 0)
	if err != nil || len(claimed) != 1 {
		f.t.Fatalf("claim: %v %+v", err, claimed)
	}
	return claimed[0]
}

func TestCallGraphReadsTheWholeGraphFromAnyTask(t *testing.T) {
	t.Parallel()
	f := newFixture(t, `{"runtime": "python", "max_pending_tasks": 100}`)
	otherWS, _, _, _ := f.addFunction("other", "reports", "summarize", `{}`)
	root := f.submit(1)[0]
	input := execution.TaskInput{Payload: execution.Payload{Encoding: execution.EncodingJSON, Data: []byte(`{"args": [], "kwargs": {}}`)}}
	children, err := f.exec.Submit(t.Context(), execution.SubmitRequest{
		Workspace: f.workspace, App: "reports", Function: "summarize", Parent: &root.ID,
		Inputs: []execution.TaskInput{input, input},
	})
	if err != nil {
		t.Fatal(err)
	}
	dependent := execution.TaskInput{
		Payload:   execution.Payload{Encoding: execution.EncodingCloudpickle, Data: []byte("pickle")},
		DependsOn: []execution.TaskID{children[0].ID},
	}
	grandchild, err := f.exec.Submit(t.Context(), execution.SubmitRequest{
		Workspace: f.workspace, App: "reports", Function: "summarize", Parent: &children[1].ID,
		Inputs: []execution.TaskInput{dependent},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.submit(1)

	graph, err := f.obs.TaskCallGraph(t.Context(), f.workspace, grandchild[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if graph.RootTaskId != uuid.UUID(root.ID) || graph.Truncated || len(graph.Nodes) != 4 {
		t.Fatalf("graph %+v", graph)
	}
	seen := map[uuid.UUID]bool{}
	for _, n := range graph.Nodes {
		if n.ParentTaskId != nil && !seen[*n.ParentTaskId] {
			t.Fatalf("node %s precedes its parent", n.TaskId)
		}
		seen[n.TaskId] = true
	}
	last := graph.Nodes[3]
	if last.TaskId != uuid.UUID(grandchild[0].ID) || len(last.DependsOn) != 1 || last.DependsOn[0] != uuid.UUID(children[0].ID) {
		t.Fatalf("grandchild node %+v", last)
	}
	if _, err := f.obs.TaskCallGraph(t.Context(), otherWS, root.ID); !errors.Is(err, observability.ErrNotFound) {
		t.Fatalf("another workspace read the graph: %v", err)
	}
}
