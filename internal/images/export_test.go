package images

import (
	"context"
	"time"
)

func ConvertPlatformImageLeased(ctx context.Context, i *Images, reference, architecture string, lease time.Duration) error {
	return i.convertPlatformImage(ctx, reference, architecture, lease)
}
