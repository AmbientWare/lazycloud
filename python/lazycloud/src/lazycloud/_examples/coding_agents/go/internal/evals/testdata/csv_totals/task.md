`TotalsByCategory(csvText)` in `report.go` sums the `amount_cents` column per
`category`. A customer's export broke it: some descriptions contain quoted
commas. Make it read any valid CSV with a header row, whatever the column
order.
