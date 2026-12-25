// Package media checks a source video and runs ffmpeg on it.
package media

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const (
	maxKeyLength    = 1024
	maxVideoBytes   = 20 << 30
	maxVideoSeconds = 2 * 3600
	clipMaxHeight   = 1080
	thumbnailWidth  = 640
)

var videoSuffixes = []string{".m4v", ".mkv", ".mov", ".mp4", ".webm"}

// Video is a checked object in the bucket.
type Video struct {
	Key             string  `json:"key"`
	DurationSeconds float64 `json:"duration_seconds"`
	// JobID names this exact version of the object, so a replaced video starts
	// fresh.
	JobID string `json:"job_id"`
}

// Inspect checks that a bucket key names a video the pipeline accepts.
func Inspect(ctx context.Context, bucket, key string) (Video, error) {
	if len(key) > maxKeyLength || !fs.ValidPath(key) {
		return Video{}, fmt.Errorf("%q is not the key of an object in the bucket", key)
	}
	if !slices.Contains(videoSuffixes, strings.ToLower(path.Ext(key))) {
		return Video{}, fmt.Errorf("%s is not one of %s", key, strings.Join(videoSuffixes, ", "))
	}
	file := filepath.Join(bucket, key)
	info, err := os.Stat(file)
	if errors.Is(err, fs.ErrNotExist) {
		return Video{}, fmt.Errorf("no object at %s", key)
	}
	if err != nil {
		return Video{}, err
	}
	if info.Size() > maxVideoBytes {
		return Video{}, fmt.Errorf("%s is larger than %d bytes", key, int64(maxVideoBytes))
	}
	seconds, err := duration(ctx, file)
	if err != nil {
		return Video{}, fmt.Errorf("%s: %w", key, err)
	}
	version := sha256.Sum256(fmt.Appendf(nil, "%s\n%d\n%d", key, info.Size(), info.ModTime().UnixNano()))
	return Video{Key: key, DurationSeconds: seconds, JobID: hex.EncodeToString(version[:8])}, nil
}

// duration is how long a video with a soundtrack to transcribe lasts.
func duration(ctx context.Context, file string) (float64, error) {
	output, err := run(ctx, "ffprobe", "-v", "error", "-of", "json", "-show_format", "-show_streams", file)
	if err != nil {
		return 0, err
	}
	var probe struct {
		Streams []struct {
			CodecType string `json:"codec_type"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(output, &probe); err != nil {
		return 0, fmt.Errorf("read what ffprobe reports: %w", err)
	}
	kinds := map[string]bool{}
	for _, stream := range probe.Streams {
		kinds[stream.CodecType] = true
	}
	if !kinds["video"] {
		return 0, errors.New("the file has no video stream")
	}
	if !kinds["audio"] {
		return 0, errors.New("the video has no audio to transcribe")
	}
	seconds, err := strconv.ParseFloat(probe.Format.Duration, 64)
	if err != nil || seconds <= 0 {
		return 0, errors.New("the video has no readable duration")
	}
	if seconds > maxVideoSeconds {
		return 0, fmt.Errorf("the video is longer than %d seconds", maxVideoSeconds)
	}
	return seconds, nil
}

// WriteAudio decodes the soundtrack to 16 kHz mono FLAC, the input Whisper
// expects.
func WriteAudio(ctx context.Context, video, target string) error {
	return ffmpeg(ctx, "-i", video, "-vn", "-ac", "1", "-ar", "16000", "-c:a", "flac", "-f", "flac", target)
}

// WriteClip cuts a stretch out of a video. It encodes the clip again so that it
// starts on the exact frame, not the previous keyframe.
func WriteClip(ctx context.Context, video string, start, end float64, target string) error {
	return ffmpeg(ctx, "-ss", seconds(start), "-i", video, "-t", seconds(end-start),
		"-map", "0:v:0", "-map", "0:a:0",
		"-vf", fmt.Sprintf(`scale=-2:min(ih\,%d)`, clipMaxHeight), "-c:v", "libx264",
		"-preset", "veryfast", "-crf", "23", "-c:a", "aac", "-b:a", "128k",
		"-movflags", "+faststart", target)
}

// WriteThumbnail saves one frame as an image.
func WriteThumbnail(ctx context.Context, video string, at float64, target string) error {
	return ffmpeg(ctx, "-ss", seconds(at), "-i", video, "-frames:v", "1",
		"-vf", fmt.Sprintf("scale=%d:-2", thumbnailWidth), "-q:v", "3", target)
}

func seconds(at float64) string { return strconv.FormatFloat(at, 'f', 3, 64) }

func ffmpeg(ctx context.Context, args ...string) error {
	_, err := run(ctx, "ffmpeg", append([]string{"-nostdin", "-hide_banner", "-loglevel", "error", "-y"}, args...)...)
	return err
}

func run(ctx context.Context, name string, args ...string) ([]byte, error) {
	output, err := exec.CommandContext(ctx, name, args...).Output()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return nil, fmt.Errorf("%s: %w: %s", name, err, exit.Stderr)
	}
	return output, err
}
