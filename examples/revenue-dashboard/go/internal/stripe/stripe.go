// Package stripe reads balance transactions from the Stripe API.
package stripe

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"revenue-dashboard/internal/revenue"
)

const (
	transactionsURL = "https://api.stripe.com/v1/balance_transactions"
	pageSize        = 100
	maxPages        = 500
)

var client = &http.Client{Timeout: 30 * time.Second}

type page struct {
	Data []struct {
		ID       string `json:"id"`
		Type     string `json:"type"`
		Amount   int64  `json:"amount"`
		Currency string `json:"currency"`
		Created  int64  `json:"created"`
	} `json:"data"`
	HasMore bool `json:"has_more"`
}

// Transactions lists what Stripe booked since a moment. Its errors are written
// for the dashboard's readers.
func Transactions(ctx context.Context, apiKey string, since time.Time) ([]revenue.Transaction, error) {
	var found []revenue.Transaction
	query := url.Values{
		"limit":        {strconv.Itoa(pageSize)},
		"created[gte]": {strconv.FormatInt(since.Unix(), 10)},
	}
	for range maxPages {
		next, err := get(ctx, apiKey, query)
		if err != nil {
			return nil, err
		}
		for _, t := range next.Data {
			found = append(found, revenue.Transaction{
				ID:       t.ID,
				Type:     t.Type,
				Amount:   t.Amount,
				Currency: t.Currency,
				Created:  time.Unix(t.Created, 0),
			})
		}
		if !next.HasMore || len(next.Data) == 0 {
			return found, nil
		}
		query.Set("starting_after", next.Data[len(next.Data)-1].ID)
	}
	return nil, fmt.Errorf("more than %d transactions since %s; this example reads them one page at a time and stops there",
		maxPages*pageSize, since.Format(time.DateOnly))
}

func get(ctx context.Context, apiKey string, query url.Values) (page, error) {
	var got page
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, transactionsURL+"?"+query.Encode(), nil)
	if err != nil {
		return got, err
	}
	request.SetBasicAuth(apiKey, "")
	response, err := client.Do(request)
	if err != nil {
		return got, errors.New("could not reach Stripe")
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		return got, errors.New("Stripe rejected the API key")
	default:
		return got, fmt.Errorf("Stripe answered %d", response.StatusCode)
	}
	if err := json.UnmarshalRead(response.Body, &got); err != nil {
		return got, errors.New("Stripe sent a response this example cannot read")
	}
	return got, nil
}
