//go:build unix

package lazycloud_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"

	lazycloud "github.com/AmbientWare/lazycloud-go"
)

const programEnv = "LAZYCLOUD_TEST_PROGRAM"

func TestMain(m *testing.M) {
	switch os.Getenv(programEnv) {
	case "demo":
		lazycloud.Main(nil, demoApp())
	case "local":
		app := lazycloud.NewApp("demo")
		lazycloud.Main(func(context.Context) error { return errors.New("ran as " + app.File) }, app)
	case "broken":
		lazycloud.Main(nil, brokenApps()...)
	}
	os.Exit(m.Run())
}

type addInput struct {
	A     int  `json:"a"`
	B     int  `json:"b"`
	Scale *int `json:"scale" default:"1"`
}

type point struct {
	X    int     `json:"x"`
	Y    float64 `json:"y" default:"2"`
	Note *string `json:"note"`
}

type node struct {
	Name     string `json:"name"`
	Children []node `json:"children,omitempty"`
}

type everyType struct {
	Points []point           `json:"points"`
	Loose  map[string]any    `json:"loose"`
	Counts map[string]int    `json:"counts"`
	When   time.Time         `json:"when"`
	Point  point             `json:"point"`
	Level  string            `json:"level" default:"low" schema:"enum=low|high"`
	Limit  *int              `json:"limit"`
	Tags   []string          `json:"tags,omitempty" schema:"enum=a|b"`
	Raw    any               `json:"raw,omitempty"`
	Exact  bool              `json:"exact,omitzero"`
	Labels map[string]string `json:"labels" default:"{\"k\":\"v\"}"`
	Day    lazycloud.Date    `json:"day" default:"2026-12-25"`
	Tree   node              `json:"tree" default:"{\"name\":\"root\"}"`
	Width  int               `json:"width,omitzero" default:"1024"`
	hidden int
}

type wrapping struct{ inner error }

func (w *wrapping) Error() string { return "wrapped: " + w.inner.Error() }
func (w *wrapping) Unwrap() error { return w.inner }

type modeInput struct {
	Mode string `json:"mode"`
}

func demoApp() *lazycloud.App {
	app := lazycloud.NewApp("demo")
	slog.SetLogLoggerLevel(slog.LevelDebug)

	app.Function("add", func(ctx context.Context, in addInput) (int, error) {
		fmt.Println("adding on stdout")
		_, _ = fmt.Fprintln(lazycloud.ErrorOutput(ctx), "adding on stderr")
		return (in.A + in.B) * *in.Scale, nil
	}, lazycloud.FunctionOptions{})
	app.Function("every_type", func(_ context.Context, in everyType) (everyType, error) {
		in.hidden++
		return in, nil
	}, lazycloud.FunctionOptions{})
	app.Function("fail", func(_ context.Context, in modeInput) (any, error) {
		switch in.Mode {
		case "nil pointer":
			return nil, (*wrapping)(nil)
		case "goexit":
			runtime.Goexit()
		}
		return "served", nil
	}, lazycloud.FunctionOptions{})
	app.Function("waits", func(ctx context.Context, _ lazycloud.None) (lazycloud.None, error) {
		_, _ = fmt.Fprint(lazycloud.Output(ctx), "waiting\n")
		<-ctx.Done()
		_, _ = fmt.Fprintf(lazycloud.Output(ctx), "stopped: %v\n", ctx.Err())
		return lazycloud.None{}, ctx.Err()
	}, lazycloud.FunctionOptions{})
	app.Function("sees", func(_ context.Context, in struct {
		Picture  lazycloud.ImageFile `json:"picture" schema:"allowed_formats=png|webp,min_size=2x2"`
		Attached *lazycloud.File     `json:"attached"`
	}) (string, error) {
		attached := "nothing"
		if in.Attached != nil {
			attached = string(in.Attached.Data)
		}
		return fmt.Sprintf("%s %dx%d with %s", in.Picture.Format, in.Picture.Width, in.Picture.Height, attached), nil
	}, lazycloud.FunctionOptions{})
	app.Function("logs", func(ctx context.Context, _ lazycloud.None) (lazycloud.None, error) {
		slog.DebugContext(ctx, "logged", "by", "slog")
		return lazycloud.None{}, nil
	}, lazycloud.FunctionOptions{})

	app.Endpoint("last", func(context.Context, lazycloud.None) (lazycloud.Reply[string], error) {
		return lazycloud.Reply[string]{Body: "finished"}, terminateSelf()
	}, lazycloud.EndpointOptions{})

	site := http.NewServeMux()
	site.HandleFunc("GET /socket", func(w http.ResponseWriter, r *http.Request) {
		socket, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		if err := terminateSelf(); err != nil {
			panic(err)
		}
		<-r.Context().Done()
		_ = socket.Write(context.WithoutCancel(r.Context()), websocket.MessageText, []byte("finished"))
		_ = socket.Close(websocket.StatusServiceRestart, "")
	})
	app.Web("site", site, lazycloud.WebOptions{})

	app.Realtime("talk", func(_ context.Context, message string) (any, error) {
		switch message {
		case "stop":
			return "finished", terminateSelf()
		case "quiet":
			quiet := make(chan string, 1)
			quiet <- "started"
			return quiet, nil
		}
		return map[string]string{"heard": message}, nil
	}, lazycloud.WebOptions{})
	return app
}

func terminateSelf() error { return syscall.Kill(os.Getpid(), syscall.SIGTERM) }

func brokenApps() []*lazycloud.App {
	app := lazycloud.NewApp("demo")
	nothing := func(context.Context, lazycloud.None) (lazycloud.None, error) { return lazycloud.None{}, nil }
	app.Function("takes_bytes", func(_ context.Context, in struct{ Data []byte }) (lazycloud.None, error) {
		return lazycloud.None{}, nil
	}, lazycloud.FunctionOptions{})
	app.Function("takes_text", func(context.Context, string) (chan int, error) { return nil, nil }, lazycloud.FunctionOptions{})
	app.Function("bad_default", func(_ context.Context, in struct {
		N int `default:"\"x\""`
	}) (time.Duration, error) {
		return 0, nil
	}, lazycloud.FunctionOptions{})
	app.Function("two_images", nothing, lazycloud.FunctionOptions{Image: &lazycloud.Image{Base: "debian", Dockerfile: "Dockerfile"}})
	app.Endpoint("points", func(context.Context, lazycloud.None) (*lazycloud.Reply[string], error) { return nil, nil }, lazycloud.EndpointOptions{})
	app.Function("hides", func(_ context.Context, in struct {
		addInput `json:"numbers"`
	}) (lazycloud.None, error) {
		return lazycloud.None{}, nil
	}, lazycloud.FunctionOptions{})
	app.Function("never_runs", nothing, lazycloud.FunctionOptions{Autoscaler: &lazycloud.Autoscaler{MaxContainers: new(0)}})
	app.Devbox("box", lazycloud.DevboxOptions{Resources: lazycloud.Resources{Memory: "4Gi", Disk: "20Gi"}, RootDisk: "20Gi"})
	app.Realtime("sends_files", func(context.Context, string) (<-chan lazycloud.ImageFile, error) { return nil, nil }, lazycloud.WebOptions{})
	return []*lazycloud.App{app}
}

func parsed(t *testing.T, text string) any {
	t.Helper()
	var value any
	if err := json.Unmarshal([]byte(text), &value); err != nil {
		t.Fatalf("%v in %s", err, text)
	}
	return value
}
