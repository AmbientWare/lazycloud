package database

import (
	"errors"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
)

// IsUniqueViolation reports whether err is PostgreSQL refusing a row that
// breaks a unique constraint.
func IsUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// Truncate keeps at most limit bytes of s from its start, cut on a rune
// boundary: PostgreSQL text refuses split UTF-8.
func Truncate(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit]
}

// TruncateTail keeps at most limit bytes of s from its end, cut on a rune
// boundary and marked with a leading ellipsis.
func TruncateTail(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	start := len(s) - limit
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return "…" + s[start:]
}

// IsForeignKeyViolation reports whether err is PostgreSQL refusing a row
// whose foreign key points at no row.
func IsForeignKeyViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23503"
}

// IntOf is *v as an int, or nil for a nil v, such as a NULL int4 column.
func IntOf(v *int32) *int {
	if v == nil {
		return nil
	}
	n := int(*v)
	return &n
}

// IDs is ids as another identifier type over the same sixteen bytes, such as
// typed identifiers as the uuid.UUIDs a query takes.
func IDs[To, From ~[16]byte](ids []From) []To {
	out := make([]To, len(ids))
	for n, id := range ids {
		out[n] = To(id)
	}
	return out
}

// MaxPage is the most rows one listing page returns.
const MaxPage = 1000

// PageSize is limit capped at MaxPage, or 100 when limit is not positive.
func PageSize[T ~int | ~int32](limit int) T {
	if limit <= 0 {
		return 100
	}
	return T(min(limit, MaxPage))
}

// Page is the first size of rows read with a limit of size+1, and whether
// more rows follow them.
func Page[R any, T ~int | ~int32](rows []R, size T) ([]R, bool) {
	if len(rows) <= int(size) {
		return rows, false
	}
	return rows[:size], true
}
