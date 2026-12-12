package edge

import (
	"io"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestATunnelWhoseCallerEndedLastsWhileItsContainerSendsAndNoLonger(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		caller, conn := net.Pipe()
		tunnel, container := net.Pipe()
		defer func() {
			if err := caller.Close(); err != nil {
				t.Error(err)
			}
		}()
		defer func() {
			if err := container.Close(); err != nil {
				t.Error(err)
			}
		}()
		go pipe(conn, strings.NewReader(""), tunnel)
		synctest.Wait()
		for range 3 {
			<-time.After(endedTunnelQuiet / 2)
			if _, err := io.WriteString(container, "part"); err != nil {
				t.Fatal(err)
			}
			var part [4]byte
			if _, err := io.ReadFull(caller, part[:]); err != nil || string(part[:]) != "part" {
				t.Fatalf("reply after the caller finished sending: %q, %v", part, err)
			}
		}
		if err := caller.SetReadDeadline(time.Now().Add(2 * endedTunnelQuiet)); err != nil {
			t.Fatal(err)
		}
		if rest, err := io.ReadAll(caller); err != nil || len(rest) != 0 {
			t.Fatalf("expected EOF after the last reply, got %q, %v", rest, err)
		}
	})
}
