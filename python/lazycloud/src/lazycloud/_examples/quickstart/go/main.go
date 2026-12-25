package main

import (
	"context"
	"fmt"

	lazycloud "github.com/AmbientWare/lazycloud-go"
)

var app = lazycloud.NewApp("quickstart")

type HelloInput struct {
	Name string `json:"name,omitzero" default:"\"world\""`
}

var hello = app.Function("hello", func(ctx context.Context, in HelloInput) (string, error) {
	fmt.Fprintf(lazycloud.Output(ctx), "Greeting %s from LazyCloud\n", in.Name)
	return "hello " + in.Name, nil
}, lazycloud.FunctionOptions{CPU: 1, Memory: "256Mi"})

type GreetInput struct {
	Name string `json:"name"`
}

type Greeting struct {
	Greeting string `json:"greeting"`
}

var greet = app.Endpoint("greet", func(ctx context.Context, in GreetInput) (Greeting, error) {
	text, err := hello.Local(ctx, HelloInput{Name: in.Name})
	return Greeting{Greeting: text}, err
}, lazycloud.EndpointOptions{Route: "/greet", Methods: []string{"POST"}})

func main() {
	lazycloud.Main(func(ctx context.Context) error {
		fmt.Println("running local")
		text, err := hello.Local(ctx, HelloInput{Name: "LazyCloud"})
		if err != nil {
			return err
		}
		fmt.Println(text)

		fmt.Println("running remote")
		text, err = hello.Remote(ctx, HelloInput{Name: "LazyCloud"})
		if err != nil {
			return err
		}
		fmt.Println(text)
		return nil
	}, app)
}
