package supervisor

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/runnerproto"
)

type sharedProcess struct {
	p       *runnerProcess
	writeMu sync.Mutex

	mu      sync.Mutex
	waiting map[string]chan runnerproto.Frame
	dead    chan struct{}
	readErr error
}

func (s *Supervisor) runShared(ctx context.Context, cfg *hostproto.Configure, slots []*slot, runs <-chan *hostproto.RunAttempt) error {
	process := &slot{sup: s, buf: make([]byte, readChunk), soleAttempt: func() (string, bool) { return soleAttempt(slots) }}
	for {
		p, err := process.start(ctx, cfg)
		if err != nil {
			s.loadFailed(&hostproto.RunnerError{Type: "RunnerStartError", Message: err.Error()})
			return ErrLoadFailed
		}
		restart, err := s.serveShared(ctx, cfg, p, slots, runs)
		process.stop(p)
		if !restart || s.isDraining() {
			return err
		}
		s.log.Info("restarting shared runner", "exit", describeExit(p.waitErr))
	}
}

func (s *Supervisor) serveShared(ctx context.Context, cfg *hostproto.Configure, p *runnerProcess, slots []*slot, runs <-chan *hostproto.RunAttempt) (bool, error) {
	stop := context.AfterFunc(ctx, p.terminate)
	defer stop()
	if loadErr := p.load(cfg, len(slots)); loadErr != nil {
		if ctx.Err() != nil {
			return false, fmt.Errorf("load handler: %w", ctx.Err())
		}
		s.loadFailed(loadErr)
		return false, ErrLoadFailed
	}
	shared := &sharedProcess{p: p, waiting: map[string]chan runnerproto.Frame{}, dead: make(chan struct{})}
	var reader sync.WaitGroup
	reader.Go(func() { shared.read(ctx, s) })
	defer reader.Wait()
	defer p.terminate()

	for _, sl := range slots {
		sl.outMu.Lock()
		sl.proc, sl.shared = p, true
		sl.outMu.Unlock()
		s.slotLoaded(sl)
	}
	loaded := time.Now()
	g, gctx := errgroup.WithContext(ctx)
	restart := make(chan struct{}, len(slots))
	for _, sl := range slots {
		g.Go(func() error {
			again, err := sl.serveThread(gctx, shared, runs)
			if again {
				restart <- struct{}{}
			}
			return err
		})
	}
	err := g.Wait()
	for _, sl := range slots {
		sl.outMu.Lock()
		sl.proc = nil
		sl.outMu.Unlock()
	}
	if err != nil {
		return false, fmt.Errorf("serve shared slots: %w", err)
	}
	select {
	case <-shared.dead:
		if !hostproto.Sleep(ctx, time.Second-time.Since(loaded)) {
			return false, fmt.Errorf("restart shared runner: %w", ctx.Err())
		}
	default:
	}
	return len(restart) > 0, nil
}

func (sl *slot) serveThread(ctx context.Context, shared *sharedProcess, runs <-chan *hostproto.RunAttempt) (bool, error) {
	for !sl.reloadAsked() {
		select {
		case <-ctx.Done():
			return false, fmt.Errorf("serve attempts: %w", ctx.Err())
		case <-shared.dead:
			return true, nil
		case <-sl.reload:
			return true, nil
		case run, ok := <-runs:
			if !ok {
				return false, nil
			}
			if !sl.sup.begin(sl, run.GetAttemptId()) {
				continue
			}
			finished, alive := shared.call(run)
			sl.finish(finished)
			if !alive {
				return true, nil
			}
		}
	}
	return true, nil
}

func (sp *sharedProcess) call(run *hostproto.RunAttempt) (*hostproto.AttemptFinished, bool) {
	attempt := run.GetAttemptId()
	input, err := resolveReferences(run.GetInput(), run.GetDependencies())
	if err != nil {
		return crashed(attempt, "InvalidInput", err.Error()), true
	}
	reply := make(chan runnerproto.Frame, 1)
	sp.mu.Lock()
	sp.waiting[attempt] = reply
	sp.mu.Unlock()
	defer func() {
		sp.mu.Lock()
		delete(sp.waiting, attempt)
		sp.mu.Unlock()
	}()
	sp.writeMu.Lock()
	err = sp.p.send(invokeFrame(run), input)
	sp.writeMu.Unlock()
	if err == nil {
		select {
		case frame := <-reply:
			if finished, err := attemptOutcome(attempt, frame); err == nil {
				return finished, true
			}
		case <-sp.dead:
		}
	}
	sp.p.terminate()
	<-sp.p.done
	<-sp.dead
	message := fmt.Sprintf("the shared runner exited during the attempt (%s)", describeExit(sp.p.waitErr))
	if sp.readErr != nil && !errors.Is(sp.readErr, errRunnerClosed) {
		message = fmt.Sprintf("runner protocol error: %v; %s", sp.readErr, message)
	}
	return crashed(attempt, "RunnerCrashed", message), false
}

func (sp *sharedProcess) read(ctx context.Context, s *Supervisor) {
	defer close(sp.dead)
	held := heldOutput{}
	for {
		frame, err := sp.p.read()
		if err != nil {
			sp.readErr = err
			return
		}
		switch frame.Type {
		case runnerproto.FrameOutput:
			var out runnerproto.Output
			if err := frame.Decode(&out); err != nil {
				sp.readErr = err
				return
			}
			s.pushOutputFrame(held, heldKey{attempt: out.AttemptId}, out.Stream, frame.Payload)
			if s.out.waitOutputSpace(ctx) != nil {
				return
			}
		case runnerproto.FrameSucceeded, runnerproto.FrameFailed:
			var header struct {
				AttemptID string `json:"attempt_id"`
			}
			if err := frame.Decode(&header); err != nil {
				sp.readErr = err
				return
			}
			sp.mu.Lock()
			reply := sp.waiting[header.AttemptID]
			sp.mu.Unlock()
			if reply == nil {
				sp.readErr = fmt.Errorf("outcome for attempt %q that is not running", header.AttemptID)
				return
			}
			s.flushHeld(held, func(k heldKey) bool { return k.attempt == header.AttemptID })
			reply <- frame
		case runnerproto.FrameLoad, runnerproto.FrameLoaded, runnerproto.FrameLoadFailed, runnerproto.FrameInvoke:
			sp.readErr = fmt.Errorf("unexpected %q frame from a shared runner", frame.Type)
			return
		default:
			sp.readErr = fmt.Errorf("unknown %q frame from a shared runner", frame.Type)
			return
		}
	}
}

func soleAttempt(slots []*slot) (string, bool) {
	var running []string
	for _, sl := range slots {
		sl.outMu.Lock()
		if attempt, ok := sl.runningAttemptLocked(); ok {
			running = append(running, attempt)
		}
		sl.outMu.Unlock()
	}
	if len(running) != 1 {
		return "", false
	}
	return running[0], true
}
