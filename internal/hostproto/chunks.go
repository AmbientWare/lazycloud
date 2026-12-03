package hostproto

import (
	"bytes"
	"errors"
	"fmt"
	"io"
)

const (
	// ForwardChunk is the most body bytes one Forward message carries.
	ForwardChunk = 32 << 10
	// APIChunk is the most body bytes one container API message carries.
	APIChunk = 256 << 10
)

// SendChunks reads r to its end and hands each read to send as its own
// slice of at most size bytes, without waiting to fill a chunk.
func SendChunks(r io.Reader, size int, send func([]byte) error) error {
	buf := make([]byte, size)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if sendErr := send(bytes.Clone(buf[:n])); sendErr != nil {
				return sendErr
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read body: %w", err)
		}
	}
}

// ForwardRefusal is the agent's answer that it could not forward an
// exchange, for the reason kind names.
func ForwardRefusal(kind ForwardErrorKind, message string) *ForwardUp {
	return &ForwardUp{Body: &ForwardUp_Error{Error: &ForwardError{Kind: kind, Message: message}}}
}
