package github

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"coding-agents/internal/settings"
)

// URL is where git clones the repository from.
func (r Repository) URL() string { return "https://github.com/" + r.Name + ".git" }

// GitEnv holds the git settings that send the token to github.com without
// writing it to any file or argument.
func (r Repository) GitEnv() map[string]string {
	credentials := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + r.Token))
	return map[string]string{
		"GIT_CONFIG_COUNT":   "1",
		"GIT_CONFIG_KEY_0":   "http.https://github.com/.extraheader",
		"GIT_CONFIG_VALUE_0": "Authorization: Basic " + credentials,
	}
}

// PushPatch commits a patch on top of a base commit and force-pushes it to a
// branch.
//
// A shallow fetch of the one base commit is all the history a patch needs. The
// push replaces the branch, so a repeated run for an issue updates its pull
// request instead of opening another.
func (r Repository) PushPatch(ctx context.Context, baseCommit, branch, message string, patch []byte) error {
	return pushPatch(ctx, r.URL(), r.GitEnv(), baseCommit, branch, message, patch)
}

func pushPatch(ctx context.Context, remote string, env map[string]string, baseCommit, branch, message string, patch []byte) error {
	directory, err := os.MkdirTemp("", "push-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(directory)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	for _, step := range []struct {
		args  []string
		input []byte
	}{
		{args: []string{"init", "--quiet"}},
		{args: []string{"fetch", "--quiet", "--depth", "1", remote, baseCommit}},
		{args: []string{"checkout", "--quiet", "--detach", "FETCH_HEAD"}},
		{args: []string{"apply", "--index", "--binary", "-"}, input: patch},
		{args: []string{
			"-c", "user.name=" + settings.CommitAuthor, "-c", "user.email=" + settings.CommitEmail,
			"commit", "--quiet", "-m", message,
		}},
		{args: []string{"push", "--quiet", "--force", remote, "HEAD:refs/heads/" + branch}},
	} {
		git := exec.CommandContext(ctx, "git", step.args...)
		git.Dir = directory
		git.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
		for name, value := range env {
			git.Env = append(git.Env, name+"="+value)
		}
		git.Stdin = bytes.NewReader(step.input)
		if _, err := git.Output(); err != nil {
			if failed, ok := errors.AsType[*exec.ExitError](err); ok {
				err = errors.New(strings.TrimSpace(string(failed.Stderr)))
			}
			return fmt.Errorf("git %s failed: %w", step.args[0], err)
		}
	}
	return nil
}
