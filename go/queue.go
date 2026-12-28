package lazycloud

import (
	"context"
	jsonv2 "encoding/json/v2"
	"fmt"
	"net/http"
	"strings"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

func encodeStored(kind, name string, value any) ([]byte, error) {
	data, err := jsonv2.Marshal(value, jsonv2.WithMarshalers(refusingBytes(errBytes)))
	if err != nil {
		return nil, fmt.Errorf("encode a value for %s %s: %w", kind, name, err)
	}
	return data, nil
}

const maxShownValueBytes = 4096

func decodeStored[T any](kind, name string, data []byte) (T, error) {
	var value T
	if err := jsonv2.Unmarshal(data, &value, resultValues()); err != nil {
		shown := strings.ToValidUTF8(string(data[:min(len(data), maxShownValueBytes)]), "")
		if len(data) > maxShownValueBytes {
			shown += fmt.Sprintf("... (%d bytes)", len(data))
		}
		return value, fmt.Errorf("%s %s holds a value that is not a %T: %w: %s", kind, name, value, err, shown)
	}
	return value, nil
}

func (q Queue[T]) path(operation ...string) []string {
	return append([]string{"queues", q.Name}, operation...)
}

// Put adds a value at the end. The first one creates the queue.
func (q Queue[T]) Put(ctx context.Context, value T) error {
	message, err := encodeStored("queue", q.Name, value)
	if err != nil {
		return err
	}
	return tell(ctx, apiRequest{
		method: http.MethodPost, path: q.path("messages"), body: api.PutQueueMessagesRequest{Messages: [][]byte{message}},
	})
}

// Pop removes and returns the oldest value, or false when the queue is empty.
// One that is not a T is removed too; the error has the start of its JSON.
func (q Queue[T]) Pop(ctx context.Context) (T, bool, error) {
	return q.first(ctx, apiRequest{method: http.MethodPost, path: q.path("pop")})
}

// Peek returns the oldest value and leaves it in the queue, or false when the
// queue is empty.
func (q Queue[T]) Peek(ctx context.Context) (T, bool, error) {
	return q.first(ctx, apiRequest{method: http.MethodGet, path: q.path("head")})
}

func (q Queue[T]) first(ctx context.Context, r apiRequest) (T, bool, error) {
	result, err := ask[api.QueueMessageResult](ctx, r)
	if err != nil || result.Message == nil {
		var none T
		return none, false, err
	}
	value, err := decodeStored[T]("queue", q.Name, *result.Message)
	return value, err == nil, err
}

// Len is how many values the queue holds.
func (q Queue[T]) Len(ctx context.Context) (int64, error) {
	info, err := ask[api.QueueInfo](ctx, apiRequest{method: http.MethodGet, path: q.path()})
	return info.Size, err
}

// Empty is whether the queue holds nothing.
func (q Queue[T]) Empty(ctx context.Context) (bool, error) {
	size, err := q.Len(ctx)
	return err == nil && size == 0, err
}

// Delete removes the queue and what it holds.
func (q Queue[T]) Delete(ctx context.Context) error {
	return tell(ctx, apiRequest{method: http.MethodDelete, path: q.path()})
}
