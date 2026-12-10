package hostsession

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs/imagefsproto"
	"github.com/AmbientWare/lazycloud/internal/images"
	"github.com/AmbientWare/lazycloud/internal/platformimages"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

const maxPlatformConversions = 2

const maxHelloPlatformImages = 16

const unknownPlatformImage = "not a platform image of this release"

type platformConversions struct {
	mu       sync.Mutex
	running  map[string]bool
	slots    chan struct{}
	wg       sync.WaitGroup
	failures *prometheus.CounterVec
}

func (c *platformConversions) claim(ctx context.Context, key string, wait bool) bool {
	select {
	case c.slots <- struct{}{}:
	default:
		if !wait {
			return false
		}
		select {
		case c.slots <- struct{}{}:
		case <-ctx.Done():
			return false
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.running[key] {
		<-c.slots
		return false
	}
	c.running[key] = true
	return true
}

func (c *platformConversions) release(key string) {
	c.mu.Lock()
	delete(c.running, key)
	c.mu.Unlock()
	<-c.slots
}

func (s *Server) convertPlatform(reference, architecture, traceparent string) {
	key := reference + " " + architecture
	if s.platform.claim(s.lifetime, key, false) {
		s.platform.wg.Go(func() { s.runPlatform(key, reference, architecture, traceparent) })
	}
}

// ConvertAtStart converts, in the background, what hosts of this release
// pull before any names it: for each of architectures, platform (the
// platform images general hosts' agents name) and the managed Python image
// of every Python version; for each of databaseArchitectures, database (the
// images database pool hosts run). Wait waits for it.
func (s *Server) ConvertAtStart(platform, architectures, database, databaseArchitectures []string) {
	s.platform.wg.Go(func() {
		references := slices.Clone(platform)
		for _, python := range images.PythonVersions() {
			source, err := s.images.ManagedSource(s.lifetime, python)
			if s.lifetime.Err() != nil {
				return
			}
			if err != nil {
				s.logger.WarnContext(s.lifetime, "pinning the managed image failed", "python", python, "error", err)
				continue
			}
			references = append(references, source)
		}
		type conversion struct{ reference, architecture string }
		var conversions []conversion
		for _, architecture := range architectures {
			for _, reference := range references {
				conversions = append(conversions, conversion{reference, architecture})
			}
		}
		for _, architecture := range databaseArchitectures {
			for _, reference := range database {
				conversions = append(conversions, conversion{reference, architecture})
			}
		}
		for _, c := range conversions {
			key := c.reference + " " + c.architecture
			if s.platform.claim(s.lifetime, key, true) {
				s.runPlatform(key, c.reference, c.architecture, "")
			}
			if s.lifetime.Err() != nil {
				return
			}
		}
	})
}

func (s *Server) runPlatform(key, reference, architecture, traceparent string) {
	defer s.platform.release(key)
	ctx, span := telemetry.StartIn(s.lifetime, s.tracer, traceparent, "images.convert_platform", trace.WithAttributes(
		attribute.String(telemetry.AttrImage, reference), attribute.String("lazycloud.architecture", architecture)))
	err := s.images.ConvertPlatformImage(ctx, reference, architecture)
	telemetry.Fail(span, err)
	if err == nil || s.lifetime.Err() != nil {
		return
	}
	cause, log, msg := "transient", s.logger.WarnContext, "converting a platform image failed"
	var unconvertible *images.ConversionError
	switch {
	case errors.Is(err, images.ErrServerDisk):
		cause, log = "server_disk", s.logger.ErrorContext
		msg = "the server cannot convert platform images on its disk; hosts get the failure until its temporary directory is writable"
	case errors.As(err, &unconvertible):
		cause = "image"
	}
	s.platform.failures.WithLabelValues(cause).Inc()
	log(s.lifetime, msg, "image", reference, "architecture", architecture, "error", err)
}

type platformState struct {
	named   []string
	running []string
	granted map[string]layerGrant
	failed  map[string]platformFailure
}

type platformFailure struct {
	reason  string
	retryAt time.Time
}

func (p *platformState) due(now time.Time) bool {
	for _, key := range slices.Concat(p.named, p.running) {
		_, granted := p.granted[key]
		_, failed := p.failed[key]
		if !granted && !failed {
			return true
		}
	}
	for _, f := range p.failed {
		if !now.Before(f.retryAt) {
			return true
		}
	}
	return anyDue(p.granted, now)
}

func (sess *session) syncPlatform(ctx context.Context, cache *syncCache) error {
	p := &sess.platform
	now := time.Now()
	if !p.due(now) {
		return nil
	}
	ctx, span := telemetry.Start(ctx, "hostsession.platform_images", trace.WithAttributes(telemetry.Host(sess.host.String())))
	defer span.End()
	var out []*hostproto.PlatformImage
	fail := func(reference, reason string, retryAt time.Time) {
		if p.failed[reference].reason != reason {
			out = append(out, &hostproto.PlatformImage{Reference: reference, Failure: reason})
		}
		if retryAt.IsZero() {
			retryAt = now.AddDate(100, 0, 0)
		}
		p.failed[reference] = platformFailure{reason: reason, retryAt: retryAt}
		delete(p.granted, reference)
	}
	var known []string
	for _, reference := range p.named {
		if platformimages.Known(reference) {
			known = append(known, reference)
		} else {
			fail(reference, unknownPlatformImage, time.Time{})
		}
	}
	var pulls []images.PlatformPull
	if len(known) > 0 {
		var err error
		if pulls, err = sess.server.images.PlatformPulls(ctx, sess.host, known); err != nil {
			return sess.server.grpcError(ctx, err)
		}
	}
	copies, err := sess.server.images.PlatformCopies(ctx, p.running)
	if err != nil {
		return sess.server.grpcError(ctx, err)
	}
	current := map[string]bool{}
	for _, pull := range pulls {
		if pull.Pull != nil {
			current[pull.Pull.Reference] = true
		}
	}
	named := len(pulls)
	p.running = p.running[:0]
	for _, c := range copies {
		if !current[c.Pull.Reference] {
			p.running = append(p.running, c.Pull.Reference)
			pulls = append(pulls, c)
		}
	}
	type due struct {
		key  string
		pull images.PlatformPull
	}
	var answer []due
	var mirrors []string
	for n, pull := range pulls {
		key := pull.Reference
		if n >= named {
			key = pull.Pull.Reference
		}
		if pull.Failure != "" {
			fail(key, pull.Failure, pull.RetryAt)
			continue
		}
		if g, ok := p.granted[key]; ok && !g.due(now) {
			continue
		}
		answer = append(answer, due{key, pull})
		if pull.Pull != nil {
			mirrors = append(mirrors, pull.Pull.Reference)
		}
	}
	sess.signLayers(ctx, cache, mirrors)
	var used []string
	for _, a := range answer {
		key, pull := a.key, a.pull
		var layers []*imagefsproto.LayerGrant
		var grant layerGrant
		err := images.ErrNotConverted
		if pull.Pull != nil {
			layers, grant, err = sess.grantLayers(ctx, cache, pull.Pull.Reference)
		}
		if errors.Is(err, images.ErrNotConverted) {
			sess.server.convertPlatform(pull.Reference, pull.Architecture, "") //nolint:contextcheck // Conversions run under the server's lifetime.
			cache.waits[images.PlatformConverted] = true
			continue
		}
		if err != nil {
			if err := sess.grantFailed(ctx, pull.Pull.Reference, err); err != nil {
				return err
			}
			continue
		}
		p.granted[key] = grant
		delete(p.failed, key)
		used = append(used, pull.Pull.Reference)
		out = append(out, &hostproto.PlatformImage{
			Reference: pull.Reference, Image: pull.Pull.Reference, Auth: registryAuthOut(pull.Pull.Auth), Platform: pull.Pull.Platform, Layers: layers,
		})
	}
	if err := sess.server.images.RecordUses(ctx, used); err != nil {
		return sess.server.grpcError(ctx, err)
	}
	if len(out) == 0 {
		return nil
	}
	msg := &hostproto.ServerMessage{
		CommandId: "platform-images:" + now.Format(time.RFC3339Nano),
		Body:      &hostproto.ServerMessage_PlatformImages{PlatformImages: &hostproto.PlatformImages{Images: out}},
	}
	return sess.stream.Send(msg)
}
