package lazycloud_test

import (
	"context"
	"fmt"

	lazycloud "github.com/AmbientWare/lazycloud-go"
)

var shop = lazycloud.NewApp("shop")

type Order struct {
	Prices  []float64 `json:"prices"`
	TaxRate float64   `json:"tax_rate" default:"0.2"`
}

var total = shop.Function("total", func(ctx context.Context, in Order) (float64, error) {
	sum := 0.0
	for _, price := range in.Prices {
		sum += price
	}
	return sum * (1 + in.TaxRate), nil
}, lazycloud.FunctionOptions{CPU: 1, Memory: "256Mi"})

// A program defines its app and hands it to Main. `go run .` runs the function
// given to Main on this machine, and `lazycloud deploy` puts the app in the cloud.
func Example() {
	lazycloud.Main(func(ctx context.Context) error {
		sum, err := total.Remote(ctx, Order{Prices: []float64{2.5, 4}, TaxRate: 0.1})
		if err != nil {
			return err
		}
		fmt.Println(sum)
		return nil
	}, shop)
}
