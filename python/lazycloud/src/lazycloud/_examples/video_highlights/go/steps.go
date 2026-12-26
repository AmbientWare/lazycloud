package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	lazycloud "github.com/AmbientWare/lazycloud-go"

	"video-highlights/internal/highlights"
	"video-highlights/internal/media"
)

// shareFor is the longest a share link lasts; a shorter artifact retention ends
// it sooner.
const shareFor = 7 * 24 * time.Hour

// highlightVideo runs every step for one video and returns its manifest and
// share link.
func highlightVideo(ctx context.Context, in runInput) (highlights.Run, error) {
	if in.MaxHighlights < 1 || in.MaxHighlights > highlights.Max {
		return highlights.Run{}, fmt.Errorf("max_highlights must be between 1 and %d", highlights.Max)
	}
	model := cmp.Or(in.Model, openAIModel)
	video, err := media.Inspect(ctx, source.MountPath, in.VideoKey)
	if err != nil {
		return highlights.Run{}, err
	}
	transcript, err := transcriptOf(ctx, video)
	if err != nil {
		return highlights.Run{}, err
	}
	plan, err := pickHighlights.Remote(ctx, pickInput{Transcript: transcript, Model: model, MaxHighlights: in.MaxHighlights})
	if err != nil {
		return highlights.Run{}, err
	}
	manifest := highlights.Manifest{
		VideoKey:        video.Key,
		DurationSeconds: video.DurationSeconds,
		Language:        transcript.Language,
		Model:           model,
		Summary:         plan.Summary,
		Chapters:        plan.Chapters,
	}
	manifest.Clips, manifest.FailedHighlights, err = cutAll(ctx, video, plan.Highlights)
	if err != nil {
		return highlights.Run{}, err
	}
	url, err := shareManifest(ctx, manifest)
	return highlights.Run{ManifestURL: url, Manifest: manifest}, err
}

// transcriptOf is the transcript an earlier run of this exact video kept, or a
// new one.
func transcriptOf(ctx context.Context, video media.Video) (highlights.Transcript, error) {
	var kept highlights.Transcript
	saved, err := os.ReadFile(transcriptPath(video))
	if err == nil {
		return kept, json.Unmarshal(saved, &kept)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return kept, err
	}
	if _, err := extractAudio.Remote(ctx, video); err != nil {
		return kept, err
	}
	return transcribe.Remote(ctx, video)
}

// cutAll cuts every pick at once, and returns the clips and the picks whose cut
// failed.
func cutAll(ctx context.Context, video media.Video, picks []highlights.Highlight) (clips []highlights.Clip, failed []highlights.Highlight, err error) {
	cuts := make([]cutInput, len(picks))
	for i, pick := range picks {
		cuts[i] = cutInput{Video: video, Number: i + 1, Pick: pick}
	}
	next := 0
	for clip, err := range cutClip.Map(ctx, cuts) {
		if _, cutFailed := errors.AsType[*lazycloud.RemoteTaskError](err); cutFailed {
			failed = append(failed, picks[next])
		} else if err != nil {
			return nil, nil, err
		} else {
			clips = append(clips, clip)
		}
		next++
	}
	return clips, failed, nil
}

// cut writes one highlight and its thumbnail, and shares both.
func cut(ctx context.Context, video media.Video, number int, pick highlights.Highlight) (highlights.Clip, error) {
	clip := highlights.Clip{
		Number:       number,
		Title:        pick.Title,
		Reason:       pick.Reason,
		StartSeconds: pick.StartSeconds,
		EndSeconds:   pick.EndSeconds,
	}
	directory, err := os.MkdirTemp("", "clip-")
	if err != nil {
		return clip, err
	}
	defer os.RemoveAll(directory)
	input := filepath.Join(source.MountPath, video.Key)
	clipPath := filepath.Join(directory, fmt.Sprintf("clip-%02d.mp4", number))
	thumbnailPath := filepath.Join(directory, fmt.Sprintf("clip-%02d.jpg", number))
	if err := media.WriteClip(ctx, input, pick.StartSeconds, pick.EndSeconds, clipPath); err != nil {
		return clip, err
	}
	middle := (pick.StartSeconds + pick.EndSeconds) / 2
	if err := media.WriteThumbnail(ctx, input, middle, thumbnailPath); err != nil {
		return clip, err
	}
	if clip.VideoURL, err = share(ctx, lazycloud.Artifact{Path: clipPath, ContentType: "video/mp4"}); err != nil {
		return clip, err
	}
	clip.ThumbnailURL, err = share(ctx, lazycloud.Artifact{Path: thumbnailPath, ContentType: "image/jpeg"})
	return clip, err
}

func shareManifest(ctx context.Context, manifest highlights.Manifest) (string, error) {
	written, err := json.Marshal(manifest, jsontext.WithIndent("  "))
	if err != nil {
		return "", err
	}
	return share(ctx, lazycloud.Artifact{Name: "manifest.json", Reader: bytes.NewReader(written), ContentType: "application/json"})
}

// share saves a file as an artifact of the current task and returns a public
// link.
func share(ctx context.Context, artifact lazycloud.Artifact) (string, error) {
	saved, err := artifact.Save(ctx)
	if err != nil {
		return "", err
	}
	link, err := saved.PublicURL(ctx, shareFor)
	return link.URL, err
}

func audioPath(video media.Video) string {
	return filepath.Join(work.Path(), video.JobID, "audio.flac")
}

func transcriptPath(video media.Video) string {
	return filepath.Join(work.Path(), video.JobID, "transcript.json")
}

func writeAudio(ctx context.Context, video media.Video) error {
	path := audioPath(video)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := media.WriteAudio(ctx, filepath.Join(source.MountPath, video.Key), path+".part"); err != nil {
		return err
	}
	return os.Rename(path+".part", path)
}

// keepTranscript saves a transcript for later runs and drops the audio it came
// from.
func keepTranscript(video media.Video, transcript highlights.Transcript) error {
	written, err := json.Marshal(transcript)
	if err != nil {
		return err
	}
	path := transcriptPath(video)
	if err := os.WriteFile(path+".part", written, 0o644); err != nil {
		return err
	}
	if err := os.Rename(path+".part", path); err != nil {
		return err
	}
	return os.Remove(audioPath(video))
}
