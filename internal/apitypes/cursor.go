package apitypes

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
)

// EncodeCursor writes v, the position after a page's last row, as the
// opaque cursor every listing returns.
func EncodeCursor(v any) string {
	data, _ := json.Marshal(v) //nolint:errchkjson // Cursor positions are plain values that always encode.
	return base64.RawURLEncoding.EncodeToString(data)
}

// DecodeCursor reads a cursor EncodeCursor wrote into v. An empty cursor
// leaves v as it is; any other string fails with ErrInvalidCursor.
func DecodeCursor(cursor string, v any) error {
	if cursor == "" {
		return nil
	}
	data, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return ErrInvalidCursor
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(v) != nil || decoder.More() || EncodeCursor(v) != cursor {
		return ErrInvalidCursor
	}
	return nil
}
