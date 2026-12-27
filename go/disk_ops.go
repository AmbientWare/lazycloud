package lazycloud

import (
	"context"
	"iter"
	"net/http"
)

// Disks yields the workspace's disks by name.
func Disks(ctx context.Context) iter.Seq2[DiskInfo, error] {
	return list(ctx, apiRequest{method: http.MethodGet, path: []string{"disks"}},
		func(page diskPage) ([]DiskInfo, *string) { return page.Disks, page.NextCursor })
}

// Delete removes the disk and everything on it. The platform refuses while a
// container holds it.
func (k Disk) Delete(ctx context.Context) error {
	return tell(ctx, apiRequest{method: http.MethodDelete, path: []string{"disks", k.Name}})
}
