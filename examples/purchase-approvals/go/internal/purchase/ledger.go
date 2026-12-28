package purchase

import (
	"context"
	"crypto/rand"
	"slices"
	"strings"
	"sync"
	"time"

	lazycloud "github.com/AmbientWare/lazycloud-go"
)

const maxRequests = 100

// Ledger keeps the requests in a map, one key per request.
type Ledger struct {
	Requests lazycloud.Map[Request]

	deciding sync.Mutex
}

// NewestFirst returns every request.
func (l *Ledger) NewestFirst(ctx context.Context) ([]Request, error) {
	var found []Request
	for id, err := range l.Requests.Keys(ctx) {
		if err != nil {
			return nil, err
		}
		request, ok, err := l.Requests.Get(ctx, id)
		if err != nil {
			return nil, err
		}
		if ok { // It did not expire since Keys listed it.
			found = append(found, request)
		}
	}
	slices.SortFunc(found, func(a, b Request) int { return b.SubmittedAt.Compare(a.SubmittedAt) })
	return found, nil
}

// Submit stores a new request, which stays until it is decided.
func (l *Ledger) Submit(ctx context.Context, submission Submission) (Request, error) {
	submission, err := submission.checked()
	if err != nil {
		return Request{}, err
	}
	count, err := l.Requests.Len(ctx)
	if err != nil {
		return Request{}, err
	}
	if count >= maxRequests {
		return Request{}, refuse(LedgerFull, "the list holds %d requests; a decided one leaves after seven days", maxRequests)
	}
	request := Request{
		Submission:  submission,
		ID:          strings.ToLower(rand.Text()),
		SubmittedAt: time.Now().UTC(),
		Status:      Pending,
	}
	return request, l.Requests.SetTTL(ctx, request.ID, request, 0)
}

// Decide approves or rejects a pending request.
//
// A map has no compare-and-set, so the lock is what stops two people from both
// deciding one request. It holds only while one container serves the app.
func (l *Ledger) Decide(ctx context.Context, id string, outcome Status, by string) (Request, error) {
	by, err := checkedText("name", by, 60)
	if err != nil {
		return Request{}, err
	}
	l.deciding.Lock()
	defer l.deciding.Unlock()
	request, ok, err := l.Requests.Get(ctx, id)
	if err != nil {
		return Request{}, err
	}
	if !ok {
		return Request{}, refuse(Unknown, "no such request; a decided one leaves after seven days")
	}
	if request, err = request.decide(outcome, by, time.Now().UTC()); err != nil {
		return Request{}, err
	}
	// Set lets the decided request expire after seven days.
	return request, l.Requests.Set(ctx, id, request)
}
