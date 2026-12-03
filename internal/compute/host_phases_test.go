package compute_test

import (
	"testing"

	"github.com/AmbientWare/lazycloud/internal/compute"
)

func TestHostLifecycleRefusesEdgesThatSkipAProof(t *testing.T) {
	t.Parallel()
	for _, e := range [][2]compute.Phase{
		{compute.PhaseStopped, compute.PhaseReady},
		{compute.PhaseResuming, compute.PhaseReady},
		{compute.PhaseReady, compute.PhaseStopping},
		{compute.PhaseReady, compute.PhaseStopped},
		{compute.PhaseStopping, compute.PhaseReady},
		{compute.PhaseDeleted, compute.PhaseFailed},
		{compute.PhaseTerminating, compute.PhaseReady},
	} {
		if e[0].CanBecome(e[1]) {
			t.Errorf("%s -> %s allowed", e[0], e[1])
		}
	}
}
