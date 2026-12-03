package hostproto

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// ErrInvalidSHA256 means a digest is not 64 lowercase hex digits.
var ErrInvalidSHA256 = errors.New("not a lowercase hex sha256 digest")

// ParseSHA256 reads a SHA-256 digest written as 64 lowercase hex digits, the
// form OCI digests use.
func ParseSHA256(h string) ([sha256.Size]byte, error) {
	var d [sha256.Size]byte
	if len(h) != hex.EncodedLen(sha256.Size) || strings.ToLower(h) != h {
		return d, fmt.Errorf("%q: %w", h, ErrInvalidSHA256)
	}
	if _, err := hex.Decode(d[:], []byte(h)); err != nil {
		return d, fmt.Errorf("%q: %w", h, ErrInvalidSHA256)
	}
	return d, nil
}

// IsSHA256 reports whether h is a SHA-256 digest ParseSHA256 reads.
func IsSHA256(h string) bool {
	_, err := ParseSHA256(h)
	return err == nil
}
