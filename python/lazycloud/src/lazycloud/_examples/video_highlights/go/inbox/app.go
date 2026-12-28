// Inbox hosts the callback receiver on LazyCloud when your own app is not ready
// yet.
//
// Deploy with `lazycloud deploy inbox.app` and put the printed URL plus
// `/video-highlights` in callbackURL in settings.go.
package main

import (
	"os"

	lazycloud "github.com/AmbientWare/lazycloud-go"

	"video-highlights/internal/callback"
)

var app = lazycloud.NewApp("video_highlights_inbox")

var _ = app.Web("highlights-receiver", callback.New(os.Getenv(callback.SigningKey)), lazycloud.WebOptions{
	CPU:         0.25,
	Memory:      "256Mi",
	Concurrency: 8,
	// Callbacks carry a signature, not a workspace token; the route checks it.
	Authorized: new(false),
	Secrets:    []string{callback.SigningKey},
})

func main() {
	lazycloud.Main(nil, app)
}
