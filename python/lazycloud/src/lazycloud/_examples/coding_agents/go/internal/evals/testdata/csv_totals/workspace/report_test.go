package report

import (
	"maps"
	"testing"
)

func TestAmountsAddUpPerCategory(t *testing.T) {
	totals, err := TotalsByCategory("category,amount_cents,description\nfood,150,lunch\nfood,225,coffee\nrent,90000,march\n")
	if err != nil || !maps.Equal(totals, map[string]int64{"food": 375, "rent": 90000}) {
		t.Fatalf("got %v, %v", totals, err)
	}
}
