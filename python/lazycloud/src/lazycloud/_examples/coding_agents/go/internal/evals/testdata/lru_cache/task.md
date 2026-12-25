Implement `Cache` in `cache.go`. `New(capacity)` returns one that holds at most
`capacity` entries. `Get(key)` returns the value and whether there is one, and
counts as a use. `Put(key, value)` stores or replaces a value, counts as a use,
and evicts the least recently used entry when the cache would grow past its
capacity.
