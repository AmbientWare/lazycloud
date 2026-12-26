// Package whisper transcribes audio with faster-whisper on a GPU, through its
// command-line tool.
package whisper

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"video-highlights/internal/highlights"
)

const (
	model    = "large-v3-turbo"
	modelDir = "/opt/whisper"
	venv     = "/opt/venv"
)

// Base is an image with the CUDA libraries the tool needs.
const Base = "nvidia/cuda:12.8.1-cudnn-runtime-ubuntu24.04"

// Install puts the tool and the model's weights in an image that starts from
// Base.
var Install = []string{
	"apt-get update && apt-get install -y --no-install-recommends python3-venv && rm -rf /var/lib/apt/lists/*",
	"python3 -m venv " + venv + " && " + venv + "/bin/pip install --no-cache-dir whisper-ctranslate2==0.5.9",
	fmt.Sprintf(`%s/bin/python -c 'from faster_whisper import download_model; download_model("%s", output_dir="%s")'`, venv, model, modelDir),
}

// Transcribe returns what is said in an audio file.
func Transcribe(ctx context.Context, audio string) (highlights.Transcript, error) {
	var transcript highlights.Transcript
	directory, err := os.MkdirTemp("", "whisper-")
	if err != nil {
		return transcript, err
	}
	defer os.RemoveAll(directory)
	command := exec.CommandContext(ctx, venv+"/bin/whisper-ctranslate2", audio,
		"--model_directory", modelDir, "--device", "cuda", "--compute_type", "float16",
		"--batched", "True", "--batch_size", "16",
		"--output_format", "json", "--output_dir", directory)
	if output, err := command.CombinedOutput(); err != nil {
		return transcript, fmt.Errorf("whisper: %w: %s", err, output[max(0, len(output)-2000):])
	}
	name := strings.TrimSuffix(filepath.Base(audio), filepath.Ext(audio)) + ".json"
	written, err := os.ReadFile(filepath.Join(directory, name))
	if err != nil {
		return transcript, err
	}
	if err := json.Unmarshal(written, &transcript); err != nil {
		return transcript, fmt.Errorf("read what whisper wrote: %w", err)
	}
	for i := range transcript.Segments {
		transcript.Segments[i].Text = strings.TrimSpace(transcript.Segments[i].Text)
	}
	return transcript, nil
}
