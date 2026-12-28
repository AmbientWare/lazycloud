// Package github comments on issues, opens pull requests and pushes branches.
package github

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

var client = &http.Client{
	Timeout:       30 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// Repository is one repository, as owner/name, with a token that may write to
// its contents, issues and pull requests.
type Repository struct {
	Name  string
	Token string
}

type pullRequest struct {
	Number  int    `json:"number,omitzero"`
	HTMLURL string `json:"html_url,omitzero"`
	Title   string `json:"title,omitzero"`
	Body    string `json:"body,omitzero"`
}

// Comment adds a comment to an issue.
func (r Repository) Comment(ctx context.Context, issue int, body string) error {
	comment := struct {
		Body string `json:"body"`
	}{body}
	return r.send(ctx, http.MethodPost, fmt.Sprintf("/issues/%d/comments", issue), comment, nil)
}

// OpenPullRequest opens a pull request from a branch, or updates the one already
// open from it, and returns its address.
func (r Repository) OpenPullRequest(ctx context.Context, branch, base, title, body string) (string, error) {
	owner, _, _ := strings.Cut(r.Name, "/")
	query := url.Values{"head": {owner + ":" + branch}, "state": {"open"}}
	var open []pullRequest
	if err := r.send(ctx, http.MethodGet, "/pulls?"+query.Encode(), nil, &open); err != nil {
		return "", err
	}
	content := pullRequest{Title: title, Body: body}
	var pull pullRequest
	if len(open) > 0 {
		err := r.send(ctx, http.MethodPatch, fmt.Sprintf("/pulls/%d", open[0].Number), content, &pull)
		return pull.HTMLURL, err
	}
	err := r.send(ctx, http.MethodPost, "/pulls", struct {
		pullRequest
		Head string `json:"head"`
		Base string `json:"base"`
	}{content, branch, base}, &pull)
	return pull.HTMLURL, err
}

func (r Repository) send(ctx context.Context, method, path string, body, into any) error {
	var encoded bytes.Buffer
	if body != nil {
		if err := json.MarshalWrite(&encoded, body); err != nil {
			return err
		}
	}
	request, err := http.NewRequestWithContext(ctx, method, "https://api.github.com/repos/"+r.Name+path, &encoded)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+r.Token)
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		reason, _ := io.ReadAll(io.LimitReader(response.Body, 500))
		return fmt.Errorf("GitHub answered %d: %s", response.StatusCode, reason)
	}
	if into == nil {
		return nil
	}
	return json.UnmarshalRead(response.Body, into)
}
