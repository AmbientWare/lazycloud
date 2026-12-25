package report

import (
	"slices"
	"strconv"
	"strings"
)

// TotalsByCategory sums a CSV's amount_cents column per category.
func TotalsByCategory(csvText string) (map[string]int64, error) {
	lines := strings.Split(strings.TrimSpace(csvText), "\n")
	header := strings.Split(lines[0], ",")
	category, amount := slices.Index(header, "category"), slices.Index(header, "amount_cents")
	totals := map[string]int64{}
	for _, line := range lines[1:] {
		fields := strings.Split(line, ",")
		cents, err := strconv.ParseInt(fields[amount], 10, 64)
		if err != nil {
			return nil, err
		}
		totals[fields[category]] += cents
	}
	return totals, nil
}
