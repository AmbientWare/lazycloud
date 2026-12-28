package main

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"os"
	"time"

	"github.com/AmbientWare/lazycloud-go"

	"github.com/AmbientWare/lazycloud/conformance/go/_exported/lazycloudclients/conformance"
	"github.com/AmbientWare/lazycloud/conformance/go/_exported/lazycloudclients/conformancereference"
)

func check(err error) {
	if err != nil {
		panic(err)
	}
}

func must[T any](value T, err error) T {
	check(err)
	return value
}

func main() {
	ctx := context.Background()
	placed := must(time.Parse(time.RFC3339, "2026-01-02T03:04:05+02:00"))
	bill := must(conformance.Receipt.Remote(ctx, conformance.ReceiptInput{Order: conformance.Order{
		ID: "o-1", Lines: []conformance.Line{{Sku: "a", Quantity: 2, Price: 1.25}}, PlacedAt: placed,
		Priority: new(conformance.OrderPriorityHigh),
	}}))
	_, err := conformance.Greet.Call(ctx, conformance.GreetInput{Times: new(0)})
	failed, _ := errors.AsType[*lazycloud.APIError](err)
	raw := "refused"
	if _, err := lazycloud.Lookup[lazycloud.Args, any]("conformance", "read").Remote(ctx, lazycloud.Args{"word": []byte("ada")}); err == nil {
		raw = "sent"
	}
	check(json.NewEncoder(os.Stdout).Encode(map[string]any{
		"receipt":  []any{bill.Order, bill.Total, bill.PlacedAt.Equal(placed), bill.Priority, bill.Note},
		"contents": must(conformance.Contents.Remote(ctx, conformance.ContentsInput{File: lazycloud.File{Data: []byte{0x89, 0xff, 0}}})),
		"total":    must(conformancereference.Total.Remote(ctx, conformancereference.TotalInput{Start: 1, Amounts: []int{2, 3}})),
		"clock":    must(conformance.Read.Remote(ctx, conformance.ReadInput{Clock: &lazycloud.DateTime{Time: placed}})),
		"bytes":    raw,
		"greet":    must(conformance.Greet.Call(ctx, conformance.GreetInput{Name: new("ada")})),
		"shelve": must(conformance.Site.Shelve(ctx, conformance.SiteShelveInput{
			Shelf: "a/b", Tags: []string{"x", "y"}, Body: conformance.Item{Name: "lamp", Size: jsontext.Value(`"L"`)},
		})),
		"stamp": must(conformance.Site.Stamp(ctx, conformance.SiteStampInput{
			At: placed, Fresh: true, Since: &placed, Exact: new(false),
			XSeen: &placed, XQuiet: new(true),
		})),
		"failed": failed.StatusCode,
	}))
}
