# Video highlights

Give the pipeline the key of a video in your S3 bucket. ffmpeg extracts the
audio on a CPU, Whisper transcribes it on a GPU, an OpenAI model picks
chapters and highlights, and parallel CPU functions cut each highlight into a
clip and a thumbnail. The run returns a manifest with share links and, when
`callbackURL` is set, posts a signed callback to your app.

With Go 1.27 or newer installed, run these commands from this downloaded
project directory:

```bash
go mod tidy
lazycloud stack init
lazycloud login
go run . configure
lazycloud deploy
lazycloud --json run app:highlight_video talks/keynote.mp4
```

Set `bucketName` and `bucketRegion` in `settings.go` first. `configure` asks
for an access key that can read the bucket and an OpenAI API key, stores them
as workspace secrets, and creates the callback signing key if the workspace
has none. Transcripts stay in the `video-highlights-work` volume, so a second
run of the same video skips the GPU.

To try the callback, deploy the receiver with `lazycloud deploy inbox.app`, set
`callbackURL` to its URL plus `/video-highlights`, and deploy the pipeline again.
`lazycloud logs --deployment highlights-receiver` shows each verified
notification.

Delete the `video_highlights` and `video_highlights_inbox` apps, the
`video-highlights-work` volume, the three secrets and the run artifacts when
you no longer need them.

[Full guide](https://docs.lazycloud.dev/examples/video-highlights)

## Keep your project reproducible

`stack init` writes agent skills to `.agents/skills` and a rules section to
`AGENTS.md`. Commit them with your code.

`go.mod` pins the SDK version that supplied this example, and `go mod tidy`
writes the checksum of every dependency to `go.sum`. Commit both files with
your code.
