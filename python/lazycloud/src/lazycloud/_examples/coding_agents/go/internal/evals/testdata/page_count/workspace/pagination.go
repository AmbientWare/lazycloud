package pagination

// PageCount is how many pages show a number of items.
func PageCount(total, perPage int) (int, error) {
	return total / perPage, nil
}
