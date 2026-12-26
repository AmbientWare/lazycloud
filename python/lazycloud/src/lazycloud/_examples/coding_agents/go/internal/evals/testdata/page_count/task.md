Users report that the last page of search results goes missing. Fix
`PageCount(total, perPage)` in `pagination.go` so it returns the number of pages
needed to show `total` items, `perPage` at a time. A `perPage` below 1 is a
caller error and returns an error.
