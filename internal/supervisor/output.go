package supervisor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

const (
	readChunk  = 32 << 10
	drainLimit = 256 << 10
)

type outputPipe struct {
	file    *os.File
	raw     syscall.RawConn
	stream  hostproto.LogStream
	pending []byte
	held    string
	partial string
	last    string
}

const lastOutputBytes = 2 << 10

const partialWait = 50 * time.Millisecond

const unattributedOutput = ""

func newOutputPipe(file *os.File, stream hostproto.LogStream) (*outputPipe, error) {
	raw, err := file.SyscallConn()
	if err != nil {
		return nil, fmt.Errorf("open output pipe: %w", err)
	}
	return &outputPipe{file: file, raw: raw, stream: stream}, nil
}

func (sl *slot) readOutput(ctx context.Context, pipe *outputPipe) {
	for {
		var done bool
		sl.outMu.Lock()
		waiting := pipe.partial != ""
		sl.outMu.Unlock()
		deadline := time.Time{}
		if waiting {
			deadline = time.Now().Add(partialWait)
		}
		_ = pipe.file.SetReadDeadline(deadline)
		err := pipe.raw.Read(func(fd uintptr) bool {
			sl.outMu.Lock()
			defer sl.outMu.Unlock()
			n, err := unix.Read(int(fd), sl.buf)
			if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EINTR) {
				return false
			}
			if n > 0 {
				sl.emitLocked(pipe, sl.buf[:n], false)
			} else {
				done = true
			}
			return true
		})
		if errors.Is(err, os.ErrDeadlineExceeded) {
			sl.outMu.Lock()
			sl.emitPartialLocked(pipe)
			sl.outMu.Unlock()
			continue
		}
		if err != nil || done {
			return
		}
		if sl.sup.out.waitOutputSpace(ctx) != nil {
			return
		}
	}
}

func (sl *slot) switchAttemptLocked(next string) (endedCancelled bool) {
	sl.flushPipesLocked()
	endedCancelled = sl.cancelled
	sl.attempt, sl.cancelled = next, false
	return endedCancelled
}

func (sl *slot) runningAttemptLocked() (string, bool) {
	return sl.attempt, sl.attempt != "" && !sl.cancelled
}

func (sl *slot) flushPipesLocked() {
	if sl.proc == nil || sl.shared {
		return
	}
	sl.drainLocked(sl.proc)
}

func (sl *slot) drainLocked(p *runnerProcess) {
	for _, pipe := range p.pipes {
		_ = pipe.raw.Control(func(fd uintptr) {
			for total := 0; total < drainLimit; {
				n, err := unix.Read(int(fd), sl.buf)
				if n <= 0 || err != nil {
					return
				}
				total += n
				sl.emitLocked(pipe, sl.buf[:n], false)
			}
		})
		sl.emitLocked(pipe, nil, true)
	}
}

func (sl *slot) emitLocked(pipe *outputPipe, data []byte, flush bool) {
	text := pipe.partial + sl.sup.redact.stream(&pipe.held, pipe.decode(data, flush), flush)
	pipe.partial = ""
	for {
		line, rest, found := strings.Cut(text, "\n")
		if !found {
			pipe.partial = text
			break
		}
		sl.pushLineLocked(pipe, line)
		text = rest
	}
	if flush {
		sl.emitPartialLocked(pipe)
	}
}

func (sl *slot) emitPartialLocked(pipe *outputPipe) {
	if pipe.partial != "" {
		sl.pushLineLocked(pipe, pipe.partial)
		pipe.partial = ""
	}
}

func (sl *slot) pushLineLocked(pipe *outputPipe, line string) {
	attempt := sl.attempt
	if sl.soleAttempt != nil {
		attempt = unattributedOutput
		if sole, ok := sl.soleAttempt(); ok {
			attempt = sole
		}
	}
	pipe.last = lastBytes(pipe.last+line+"\n", lastOutputBytes)
	sl.sup.out.push(outputMessage(attempt, pipe.stream, line))
}

func lastBytes(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	return strings.ToValidUTF8(text[len(text)-limit:], "")
}

func outputMessage(attempt string, stream hostproto.LogStream, text string) *hostproto.SupervisorMessage {
	return &hostproto.SupervisorMessage{Body: &hostproto.SupervisorMessage_Output{Output: &hostproto.OutputChunk{
		AttemptId: attempt,
		Stream:    stream,
		Data:      text,
		Time:      timestamppb.Now(),
	}}}
}

func (p *outputPipe) decode(data []byte, flush bool) string {
	buf := append(p.pending, data...)
	cut := len(buf)
	if !flush {
		cut = completeUTF8(buf)
	}
	p.pending = append([]byte(nil), buf[cut:]...)
	return strings.ToValidUTF8(string(buf[:cut]), "�")
}

func completeUTF8(b []byte) int {
	for i := len(b) - 1; i >= 0 && i >= len(b)-utf8.UTFMax; i-- {
		if utf8.RuneStart(b[i]) {
			if utf8.FullRune(b[i:]) {
				return len(b)
			}
			return i
		}
	}
	return len(b)
}
