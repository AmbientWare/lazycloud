package report

import (
	"maps"
	"testing"
)

func TestQuotedFieldsStayWhole(t *testing.T) {
	for name, test := range map[string]struct {
		csv  string
		want map[string]int64
	}{
		"commas":   {"description,category,amount_cents\n\"Pens, blue\",office,310\n\"Paper, A4\",office,490\n", map[string]int64{"office": 800}},
		"newlines": {"category,description,amount_cents\ntravel,\"Taxi\nto airport\",3000\ntravel,Train,1250\n", map[string]int64{"travel": 4250}},
	} {
		if totals, err := TotalsByCategory(test.csv); err != nil || !maps.Equal(totals, test.want) {
			t.Errorf("quoted %s: got %v, %v, want %v", name, totals, err, test.want)
		}
	}
}
