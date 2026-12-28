package lazycloud_test

import (
	"context"
	"fmt"
	"iter"
	"net/http"
	"strings"
	"time"

	lazycloud "github.com/AmbientWare/lazycloud-go"
)

func ExampleApp_Function() {
	app := lazycloud.NewApp("reports")

	type Text struct {
		Text string `json:"text"`
	}
	countWords := app.Function("count_words", func(ctx context.Context, in Text) (int, error) {
		return len(strings.Fields(in.Text)), nil
	}, lazycloud.FunctionOptions{CPU: 2, Memory: "1Gi", Retries: new(2)})

	lazycloud.Main(func(ctx context.Context) error {
		here, err := countWords.Local(ctx, Text{Text: "in this process"})
		if err != nil {
			return err
		}
		inCloud, err := countWords.Remote(ctx, Text{Text: "in the cloud"})
		if err != nil {
			return err
		}
		fmt.Println(here, inCloud)

		texts := []Text{{Text: "many at once"}, {Text: "each in its own task"}}
		for words, err := range countWords.Map(ctx, texts) {
			if err != nil {
				return err
			}
			fmt.Println(words)
		}
		return nil
	}, app)
}

func ExampleApp_Endpoint() {
	app := lazycloud.NewApp("orders")

	type Order struct {
		Item     string `json:"item"`
		Quantity int    `json:"quantity"`
	}
	createOrder := app.Endpoint("create_order", func(ctx context.Context, in Order) (Order, error) {
		return in, nil
	}, lazycloud.EndpointOptions{Route: "/orders", Methods: []string{"POST"}})

	lazycloud.Main(func(ctx context.Context) error {
		response, err := createOrder.Request(ctx, Order{Item: "tea", Quantity: 2})
		if err != nil {
			return err
		}
		var order Order
		if err := response.JSON(&order); err != nil {
			return err
		}
		fmt.Println(response.StatusCode, order.Item)
		return nil
	}, app)
}

func ExampleApp_Web() {
	app := lazycloud.NewApp("site")

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	site := app.Web("site", mux, lazycloud.WebOptions{Concurrency: 16, Authorized: new(false)})

	lazycloud.Main(func(ctx context.Context) error {
		response, err := site.Request(ctx, lazycloud.WebRequest{Method: "GET", Path: "/health"})
		if err != nil {
			return err
		}
		fmt.Println(response.StatusCode)
		return nil
	}, app)
}

func ExampleApp_Realtime() {
	app := lazycloud.NewApp("chat")

	app.Realtime("talk", func(ctx context.Context, message string) (iter.Seq[string], error) {
		return strings.FieldsSeq(message), nil // each word is sent as its own message
	}, lazycloud.WebOptions{})

	lazycloud.Main(nil, app)
}

func ExampleApp_Pod() {
	app := lazycloud.NewApp("tools")

	server := app.Pod("files", lazycloud.PodOptions{
		Image:   &lazycloud.Image{PythonVersion: "3.12"},
		Command: []string{"python", "-m", "http.server", "8080"},
		Ports:   map[string]int{"http": 8080},
	})

	lazycloud.Main(func(ctx context.Context) error {
		instance, err := server.Create(ctx, lazycloud.PodRun{})
		if err != nil {
			return err
		}
		fmt.Println(instance.URL)
		return instance.Stop(ctx)
	}, app)
}

func ExampleApp_Devbox() {
	app := lazycloud.NewApp("dev")

	// Once deployed, `lazycloud ssh box` opens a shell in it.
	app.Devbox("box", lazycloud.DevboxOptions{
		RootDisk: "100Gi",
		CPU:      4,
		Memory:   "16Gi",
		KeepWarm: new(time.Hour),
	})

	lazycloud.Main(nil, app)
}

func ExampleApp_Sandbox() {
	app := lazycloud.NewApp("agents")

	sandbox := app.Sandbox("worker", lazycloud.SandboxOptions{
		Image: &lazycloud.Image{PythonVersion: "3.12"},
	})

	lazycloud.Main(func(ctx context.Context) error {
		instance, err := sandbox.Create(ctx, lazycloud.SandboxRun{})
		if err != nil {
			return err
		}
		// WithoutCancel, so that Ctrl+C still stops the sandbox.
		defer func() { _ = instance.Stop(context.WithoutCancel(ctx)) }()

		if err := instance.Files.Write(ctx, "/workspace/hello.py", []byte("print('hello')"), 0o644); err != nil {
			return err
		}
		result, err := instance.Run(ctx, lazycloud.SandboxCommand{Command: []string{"python", "hello.py"}})
		if err != nil {
			return err
		}
		fmt.Println(*result.ExitCode, result.Stdout)
		return nil
	}, app)
}
