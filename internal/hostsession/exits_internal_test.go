package hostsession

import (
	"strconv"
	"strings"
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
		shown   bool
		stop    execution.StopReason
	}{
		{hostproto.ExitReason_EXIT_REASON_CRASHED, 139, "the container exited", true, execution.StopCrashed},
		{hostproto.ExitReason_EXIT_REASON_LOST, 143, "disk data stopped being served", false, execution.StopCrashed},
		{hostproto.ExitReason_EXIT_REASON_STOPPED, 143, "the container was stopped", false, execution.StopRequested},
		{hostproto.ExitReason_EXIT_REASON_OUT_OF_MEMORY, 137, "the container ran out of memory", false, execution.StopOutOfMemory},
		{hostproto.ExitReason_EXIT_REASON_EXITED, 7, "the command exited with code 7", true, execution.StopExited},
	} {
		exit := exitIn(&hostproto.ContainerExit{Reason: row.reason, ExitCode: row.code, Message: row.message})
		shown := strings.Contains(exit.Message, strconv.Itoa(int(row.code)))
		if exit.Reason != row.stop || !strings.Contains(exit.Message, row.message) || shown != row.shown {
			t.Errorf("%v: %s %q; want %s, the agent's message, and the code shown %v", row.reason, exit.Reason, exit.Message, row.stop, row.shown)
		}
	}
}
