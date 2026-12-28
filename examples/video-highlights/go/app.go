// Video-highlights turns a video in your S3 bucket into chapters, highlight
// clips and thumbnails.
//
// Set your bucket in settings.go, store the secrets with `go run . configure`,
// then deploy with `lazycloud deploy`.
package main

import (
	"context"
	"errors"
	"os"
	"time"

	lazycloud "github.com/AmbientWare/lazycloud-go"

	"video-highlights/internal/highlights"
	"video-highlights/internal/media"
	"video-highlights/internal/whisper"
)

var app = lazycloud.NewApp("video_highlights")

var (
	bucketAccessKey = lazycloud.Secret{Name: "VIDEO_BUCKET_ACCESS_KEY"}
	bucketSecretKey = lazycloud.Secret{Name: "VIDEO_BUCKET_SECRET_KEY"}
	openAIKey       = lazycloud.Secret{Name: "OPENAI_API_KEY"}
)

var (
	source = lazycloud.CloudBucket{
		Name:      bucketName,
		MountPath: "/videos",
		AccessKey: bucketAccessKey.Name,
		SecretKey: bucketSecretKey.Name,
		Region:    bucketRegion,
		ReadOnly:  true,
	}
	work = lazycloud.Volume{Name: "video-highlights-work", MountPath: "/work"}
)

var (
	ffmpegImage = &lazycloud.Image{Commands: []string{
		"apt-get update && apt-get install -y --no-install-recommends ffmpeg && rm -rf /var/lib/apt/lists/*",
	}}
	whisperImage = &lazycloud.Image{Base: whisper.Base, Commands: whisper.Install}
)

type runInput struct {
	VideoKey string `json:"video_key"`
	// Model is openAIModel when empty.
	Model         string `json:"model,omitzero"`
	MaxHighlights int    `json:"max_highlights,omitzero" default:"6"`
}

var _ = app.Function("highlight_video", highlightVideo, lazycloud.FunctionOptions{
	Image:       ffmpegImage,
	Volumes:     []lazycloud.VolumeMount{source, work},
	CPU:         0.25,
	Memory:      "1Gi",
	Concurrency: 4,
	Timeout:     3 * time.Hour,
	Retries:     new(0),
	Preemptible: new(false),
	CallbackURL: callbackURL,
})

var extractAudio = app.Function("extract_audio", func(ctx context.Context, video media.Video) (lazycloud.None, error) {
	return lazycloud.None{}, writeAudio(ctx, video)
}, lazycloud.FunctionOptions{
	Image:      ffmpegImage,
	Volumes:    []lazycloud.VolumeMount{source, work},
	CPU:        1,
	Memory:     "1Gi",
	Timeout:    30 * time.Minute,
	Retries:    new(2),
	RetryDelay: 10 * time.Second,
	Autoscaler: &lazycloud.Autoscaler{MaxContainers: new(4)},
})

var transcribe = app.Function("transcribe", func(ctx context.Context, video media.Video) (highlights.Transcript, error) {
	transcript, err := whisper.Transcribe(ctx, audioPath(video))
	if err != nil {
		return transcript, err
	}
	transcript.DurationSeconds = video.DurationSeconds
	return transcript, keepTranscript(video, transcript)
}, lazycloud.FunctionOptions{
	Image:      whisperImage,
	Volumes:    []lazycloud.VolumeMount{work},
	GPU:        []lazycloud.GPUType{lazycloud.L4, lazycloud.A10G, lazycloud.T4},
	CPU:        2,
	Memory:     "8Gi",
	Timeout:    time.Hour,
	Retries:    new(2),
	RetryDelay: 10 * time.Second,
	KeepWarm:   new(time.Minute),
	Autoscaler: &lazycloud.Autoscaler{MaxContainers: new(2)},
})

type pickInput struct {
	Transcript    highlights.Transcript `json:"transcript"`
	Model         string                `json:"model"`
	MaxHighlights int                   `json:"max_highlights"`
}

var pickHighlights = app.Function("pick_highlights", func(ctx context.Context, in pickInput) (highlights.Plan, error) {
	return highlights.Pick(ctx, os.Getenv(openAIKey.Name), in.Model, in.Transcript, in.MaxHighlights)
}, lazycloud.FunctionOptions{
	Secrets:     []string{openAIKey.Name},
	CPU:         0.25,
	Memory:      "512Mi",
	Concurrency: 4,
	Timeout:     10 * time.Minute,
	Retries:     new(3),
	RetryDelay:  20 * time.Second,
})

type cutInput struct {
	Video  media.Video          `json:"video"`
	Number int                  `json:"number"`
	Pick   highlights.Highlight `json:"pick"`
}

var cutClip = app.Function("cut_clip", func(ctx context.Context, in cutInput) (highlights.Clip, error) {
	return cut(ctx, in.Video, in.Number, in.Pick)
}, lazycloud.FunctionOptions{
	Image:      ffmpegImage,
	Volumes:    []lazycloud.VolumeMount{source},
	CPU:        2,
	Memory:     "2Gi",
	Timeout:    15 * time.Minute,
	Retries:    new(2),
	RetryDelay: 10 * time.Second,
	Autoscaler: &lazycloud.Autoscaler{MaxContainers: new(highlights.Max)},
})

func main() {
	lazycloud.Main(run, app)
}

func run(ctx context.Context) error {
	if len(os.Args) == 2 && os.Args[1] == "configure" {
		return configure(ctx)
	}
	return errors.New("usage: go run . configure")
}
