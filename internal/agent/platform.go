package agent

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/client"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

type platformImages struct {
	named []string

	mu      sync.Mutex
	images  map[string]*hostproto.PlatformImage
	changed chan struct{}
}

func newPlatformImages(references ...string) *platformImages {
	return &platformImages{
		named:  slices.Compact(slices.Sorted(slices.Values(references))),
		images: map[string]*hostproto.PlatformImage{}, changed: make(chan struct{}),
	}
}

func (p *platformImages) update(images []*hostproto.PlatformImage) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, image := range images {
		if slices.Contains(p.named, image.GetReference()) {
			p.images[image.GetReference()] = image
		}
	}
	close(p.changed)
	p.changed = make(chan struct{})
}

func (p *platformImages) forgetFailures() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for reference, image := range p.images {
		if image.GetFailure() != "" {
			delete(p.images, reference)
		}
	}
}

const platformListTimeout = 5 * time.Second

func (a *Agent) runningPlatformImages(ctx context.Context) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, platformListTimeout)
	defer cancel()
	list, err := a.docker.ContainerList(ctx, client.ContainerListOptions{
		Filters: client.Filters{}.Add("label", labelHost+"="+a.identity.HostID),
	})
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	var out []string
	for _, summary := range list.Items {
		switch summary.Labels[labelKind] {
		case kindMount, kindHolder:
			if !slices.Contains(out, summary.Image) {
				out = append(out, summary.Image)
			}
		}
	}
	return out, nil
}

func (a *Agent) platformImage(ctx context.Context, reference string) (string, error) {
	image, err := a.platform.await(ctx, reference)
	if err != nil {
		return "", err
	}
	_, digest, _ := strings.Cut(image.GetImage(), "@")
	err = telemetry.Step(ctx, "agent.layer_grant", func(ctx context.Context) error {
		return a.layers.grant(ctx, "platform:"+digest, image.GetLayers())
	}, attribute.Int("lazycloud.layers", len(image.GetLayers())))
	if err != nil {
		return "", err
	}
	pullCtx, pull := telemetry.Start(ctx, "agent.image_pull", trace.WithAttributes(attribute.String(telemetry.AttrImage, reference)))
	pulled, err := a.images.ensure(pullCtx, image.GetImage(), image.GetAuth(), image.GetPlatform())
	pull.SetAttributes(attribute.Bool("lazycloud.pulled", pulled))
	telemetry.Fail(pull, err)
	if err != nil {
		return "", err
	}
	return image.GetImage(), nil
}

func (p *platformImages) await(ctx context.Context, reference string) (*hostproto.PlatformImage, error) {
	for {
		p.mu.Lock()
		image, changed := p.images[reference], p.changed
		p.mu.Unlock()
		if image.GetFailure() != "" {
			return nil, fmt.Errorf("platform image %s cannot be converted: %s", reference, image.GetFailure())
		}
		if image != nil {
			return image, nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, fmt.Errorf("wait for platform image %s: %w", reference, ctx.Err())
		}
	}
}
