package report

import (
	"bytes"
	"fmt"
	"html/template"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Totals is one row of queries/totals.sql.
type Totals struct {
	Orders       int64 `json:"orders"`
	RevenueCents int64 `json:"revenue_cents"`
	Customers    int64 `json:"customers"`
	Refunds      int64 `json:"refunds"`
}

// ProductSales is one row of queries/top_products.sql.
type ProductSales struct {
	Product      string `json:"product"`
	Orders       int64  `json:"orders"`
	RevenueCents int64  `json:"revenue_cents"`
}

// Figures is everything the queries returned for a week and the one before.
type Figures struct {
	Week        Week           `json:"week"`
	Totals      Totals         `json:"totals"`
	Previous    Totals         `json:"previous"`
	TopProducts []ProductSales `json:"top_products"`
}

// Report is a week's figures, and the commentary when the model wrote one that
// passed the check.
type Report struct {
	Figures    Figures `json:"figures"`
	Commentary *string `json:"commentary"`
}

type table [][]string

func (f Figures) tables() []table {
	now, before := f.Totals, f.Previous
	tables := []table{{
		{"", "This week", "Week before", "Change"},
		{"Orders", grouped(now.Orders), grouped(before.Orders), change(now.Orders, before.Orders)},
		{"Revenue", money(now.RevenueCents), money(before.RevenueCents), change(now.RevenueCents, before.RevenueCents)},
		{"Customers", grouped(now.Customers), grouped(before.Customers), change(now.Customers, before.Customers)},
		{"Refunds", grouped(now.Refunds), grouped(before.Refunds), change(now.Refunds, before.Refunds)},
	}}
	if len(f.TopProducts) > 0 {
		products := table{{"Top products", "Orders", "Revenue"}}
		for _, p := range f.TopProducts {
			products = append(products, []string{p.Product, grouped(p.Orders), money(p.RevenueCents)})
		}
		tables = append(tables, products)
	}
	return tables
}

func change(current, previous int64) string {
	if previous == 0 {
		return "n/a"
	}
	return fmt.Sprintf("%+.1f%%", float64(current-previous)*100/float64(previous))
}

func money(cents int64) string {
	return fmt.Sprintf("$%s.%02d", grouped(cents/100), cents%100)
}

// grouped writes 12345 as 12,345.
func grouped(n int64) string {
	digits := strconv.FormatInt(n, 10)
	for i := len(digits) - 3; i > 0; i -= 3 {
		digits = digits[:i] + "," + digits[i:]
	}
	return digits
}

// Title is the report's heading and the email's subject.
func (r Report) Title() string { return "Weekly report: " + r.Figures.Week.Label() }

// Text is the tables as aligned plain text: what the model reads and what Slack
// shows.
func (f Figures) Text() string {
	var blocks []string
	for _, t := range f.tables() {
		blocks = append(blocks, t.aligned())
	}
	return strings.Join(blocks, "\n\n")
}

// Text is the whole report without formatting.
func (r Report) Text() string {
	parts := []string{r.Title(), r.Figures.Text()}
	if r.Commentary != nil {
		parts = []string{r.Title(), *r.Commentary, r.Figures.Text()}
	}
	return strings.Join(parts, "\n\n")
}

func (t table) aligned() string {
	widths := make([]int, len(t[0]))
	for _, row := range t {
		for i, cell := range row {
			widths[i] = max(widths[i], utf8.RuneCountInString(cell))
		}
	}
	var lines []string
	for _, row := range t {
		line := fmt.Sprintf("%-*s", widths[0], row[0])
		for i, cell := range row[1:] {
			line += fmt.Sprintf("   %*s", widths[i+1], cell)
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

var emailHTML = template.Must(template.New("email").Parse(`<h2>{{.Title}}</h2>
{{with .Commentary}}<p>{{.}}</p>
{{end}}{{range .Tables}}<table cellpadding="6" style="border-collapse: collapse; text-align: right">
{{range $i, $row := .}}<tr>{{range $j, $cell := $row}}
{{- if eq $i 0}}<th>{{$cell}}</th>
{{- else if eq $j 0}}<td style="text-align: left">{{$cell}}</td>
{{- else}}<td>{{$cell}}</td>{{end}}{{end}}</tr>
{{end}}</table>
{{end}}`))

// HTML is the report as an email body.
func (r Report) HTML() (string, error) {
	var body bytes.Buffer
	err := emailHTML.Execute(&body, struct {
		Title      string
		Commentary *string
		Tables     []table
	}{r.Title(), r.Commentary, r.Figures.tables()})
	return body.String(), err
}
