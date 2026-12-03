// Package convert converts the platform images and the managed image for
// this host's architecture into a database, as a server whose host named
// them does. The acceptance tests, built with the race detector, run its
// command against their template database: conversion under the
// instrumentation takes many times longer, and every test's database
// clones the result.
package convert

import (
	"context"
	"fmt"
	"runtime"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/images"
	"github.com/AmbientWare/lazycloud/internal/platformimages"
	"github.com/AmbientWare/lazycloud/internal/secrets"
	"github.com/AmbientWare/lazycloud/internal/storage"
)

// Spec is what Run converts into: the database URL, the object store, the
// images owner's settings and the managed Python version.
type Spec struct {
	Database string
	Store    storage.Config
	Images   images.Config
	Python   string
}

// Run converts the images spec names into its database.
func Run(ctx context.Context, spec Spec) error {
	pool, err := database.Open(ctx, spec.Database)
	if err != nil {
		return err
	}
	defer pool.Close()
	key, err := secrets.NewFileKey(make([]byte, 32))
	if err != nil {
		return err
	}
	exec := execution.NewExecution(pool)
	im, err := images.NewImages(pool, exec, secrets.NewSecrets(pool, key), storage.NewStorage(pool, spec.Store, compute.NewCompute(pool, nil, compute.Config{})), spec.Images)
	if err != nil {
		return err
	}
	source, err := im.ManagedSource(ctx, spec.Python)
	if err != nil {
		return err
	}
	references := append(platformimages.All(), source)
	g, converting := errgroup.WithContext(ctx)
	for _, reference := range references {
		g.Go(func() error {
			began := time.Now()
			if err := im.ConvertPlatformImage(converting, reference, runtime.GOARCH); err != nil {
				return err
			}
			fmt.Printf("converted %s in %s\n", reference, time.Since(began).Round(time.Millisecond))
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return err //nolint:wrapcheck // The conversion names its image.
	}
	var converted int
	if err := pool.QueryRow(ctx, "select count(*) from platform_images where mirror is not null").Scan(&converted); err != nil {
		return fmt.Errorf("count the converted images: %w", err)
	}
	if converted != len(references) {
		return fmt.Errorf("%d of %d images converted", converted, len(references))
	}
	return nil
}
