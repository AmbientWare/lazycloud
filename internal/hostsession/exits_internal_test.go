package hostsession

import (
	"testing"

	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

func TestAnExitShowsItsCodeOnlyWhenTheProcessEndedOnItsOwn(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		reason  hostproto.ExitReason
		code    int32
		message string
		want    string
		stop    execution.StopReason
	}{
		{hostproto.ExitReason_EXIT_REASON_CRASHED, 139, "the container exited", "exit code 139: the container exited", execution.StopCrashed},
		{hostproto.ExitReason_EXIT_REASON_LOST, 143, "disk data stopped being served", "disk data stopped being served", execution.StopCrashed},
		{hostproto.ExitReason_EXIT_REASON_STOPPED, 143, "the container was stopped", "the container was stopped", execution.StopRequested},
		{hostproto.ExitReason_EXIT_REASON_OUT_OF_MEMORY, 137, "the container ran out of memory", "the container ran out of memory", execution.StopOutOfMemory},
		{hostproto.ExitReason_EXIT_REASON_EXITED, 7, "the command exited with code 7", "the command exited with code 7", execution.StopExited},
	} {
		exit := exitIn(&hostproto.ContainerExit{Reason: row.reason, ExitCode: row.code, Message: row.message})
		if exit.Message != row.want || exit.Reason != row.stop {
			t.Errorf("%v: %s %q; want %s %q", row.reason, exit.Reason, exit.Message, row.stop, row.want)
		}
	}
}
