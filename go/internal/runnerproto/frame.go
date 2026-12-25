package runnerproto

import (
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
)

// Frame size limits from contracts/runner.yaml.
const (
	maxHeaderBytes  = 4 << 20
	MaxPayloadBytes = 64 << 20
	MaxOutputBytes  = 256 << 10
	maxConcurrency  = 256
)

// Read returns the supervisor's next message, a *Load or an *Invoke, and its
// payload. The error is io.EOF when the stream ends between frames.
func Read(r io.Reader) (any, []byte, error) {
	header, err := readSection(r, maxHeaderBytes)
	if err != nil {
		return nil, nil, err
	}
	payload, err := readSection(r, MaxPayloadBytes)
	if errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF
	}
	if err != nil {
		return nil, nil, err
	}
	message, err := decode(header)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid frame header: %w", err)
	}
	return message, payload, nil
}

func decode(header []byte) (any, error) {
	var envelope struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(header, &envelope); err != nil {
		return nil, fmt.Errorf("read its type: %w", err)
	}
	switch envelope.Type {
	case string(LoadTypeLoad):
		var load Load
		if err := json.Unmarshal(header, &load); err != nil {
			return nil, fmt.Errorf("read load: %w", err)
		}
		if !load.ProtocolVersion.Valid() {
			return nil, fmt.Errorf("protocol version %d is not supported", load.ProtocolVersion)
		}
		if load.Concurrency != nil && (*load.Concurrency < 1 || *load.Concurrency > maxConcurrency) {
			return nil, fmt.Errorf("concurrency %d is not between 1 and %d", *load.Concurrency, maxConcurrency)
		}
		if load.Http != nil && !load.Http.Kind.Valid() {
			return nil, fmt.Errorf("unknown http kind %q", load.Http.Kind)
		}
		return &load, nil
	case string(InvokeTypeInvoke):
		var invoke Invoke
		if err := json.Unmarshal(header, &invoke); err != nil {
			return nil, fmt.Errorf("read invoke: %w", err)
		}
		if invoke.TaskId == "" || invoke.AttemptId == "" {
			return nil, errors.New("invoke names no task or attempt")
		}
		return &invoke, nil
	}
	return nil, fmt.Errorf("unknown type %q", envelope.Type)
}

// Write sends header as JSON and then payload.
func Write(w io.Writer, header any, payload []byte) error {
	encoded, err := json.Marshal(header)
	if err != nil {
		return fmt.Errorf("encode frame header: %w", err)
	}
	if len(encoded) > maxHeaderBytes || len(payload) > MaxPayloadBytes {
		return fmt.Errorf("a frame of %d header and %d payload bytes exceeds the limits", len(encoded), len(payload))
	}
	prefix := binary.BigEndian.AppendUint32(nil, uint32(len(encoded))) //nolint:gosec // G115: bounded by the check above.
	prefix = append(prefix, encoded...)
	prefix = binary.BigEndian.AppendUint32(prefix, uint32(len(payload))) //nolint:gosec // G115: bounded by the check above.
	frame := net.Buffers{prefix, payload}
	if _, err := frame.WriteTo(w); err != nil {
		return fmt.Errorf("write frame: %w", err)
	}
	return nil
}

func readSection(r io.Reader, limit uint32) ([]byte, error) {
	var prefix [4]byte
	if _, err := io.ReadFull(r, prefix[:]); err != nil {
		return nil, fmt.Errorf("read frame length: %w", err)
	}
	length := binary.BigEndian.Uint32(prefix[:])
	if length > limit {
		return nil, fmt.Errorf("a frame section of %d bytes exceeds %d", length, limit)
	}
	section := make([]byte, length)
	if _, err := io.ReadFull(r, section); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return nil, fmt.Errorf("read frame: %w", err)
	}
	return section, nil
}
