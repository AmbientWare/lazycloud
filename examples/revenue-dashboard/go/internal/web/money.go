package web

import (
	"fmt"
	"strconv"
	"strings"
)

var symbols = map[string]string{"usd": "$", "eur": "€", "gbp": "£", "jpy": "¥"}

// decimalPlaces is how Stripe counts a currency: most in hundredths, some in
// whole units or in thousandths.
func decimalPlaces(currency string) int {
	switch currency {
	case "bif", "clp", "djf", "gnf", "jpy", "kmf", "krw", "mga", "pyg", "rwf", "ugx", "vnd", "vuv", "xaf", "xof", "xpf":
		return 0
	case "bhd", "jod", "kwd", "omr", "tnd":
		return 3
	}
	return 2
}

func unitCents(currency string) int64 {
	unit := int64(1)
	for range decimalPlaces(currency) {
		unit *= 10
	}
	return unit
}

// money writes 123450 as $1,234.50 in usd and 1,234.50 SEK in sek.
func money(cents int64, currency string) string {
	return formatMoney(cents, currency, true)
}

func formatMoney(cents int64, currency string, fraction bool) string {
	sign := ""
	if cents < 0 {
		sign, cents = "-", -cents
	}
	unit := unitCents(currency)
	text := strconv.FormatInt(cents/unit, 10)
	for i := len(text) - 3; i > 0; i -= 3 {
		text = text[:i] + "," + text[i:]
	}
	if fraction && unit > 1 {
		text += fmt.Sprintf(".%0*d", decimalPlaces(currency), cents%unit)
	}
	if symbol, ok := symbols[currency]; ok {
		return sign + symbol + text
	}
	return sign + text + " " + strings.ToUpper(currency)
}
