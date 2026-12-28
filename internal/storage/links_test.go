package storage_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	. "github.com/AmbientWare/lazycloud/internal/storage"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func TestDownloadLinksLastTheirLifetimeAndOnlyTheirs(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t, volumeSpec)
	s := f.storage
	if _, err := s.CreateVolume(ctx, f.ws, "data"); err != nil {
		t.Fatal(err)
	}
	putFile(t, s, f, "a.txt", []byte("alpha"))
	week := 7 * 24 * 3600
	read := func(method apitypes.PresignVolumeFileRequestMethod, seconds *int) apitypes.PresignedUrl {
		t.Helper()
		url, err := s.PresignVolumeFile(ctx, f.ws, "data", apitypes.PresignVolumeFileRequest{Path: "a.txt", Method: method, ExpiresSeconds: seconds})
		if err != nil {
			t.Fatal(err)
		}
		return url
	}
	long := read(apitypes.PresignVolumeFileRequestMethodGet, &week)
	if usual := read(apitypes.PresignVolumeFileRequestMethodGet, nil); !long.ExpiresAt.After(usual.ExpiresAt) {
		t.Fatalf("a week-long link expires at %s, no later than the usual link's %s", long.ExpiresAt, usual.ExpiresAt)
	}
	if upload := read(apitypes.PresignVolumeFileRequestMethodPut, &week); !upload.ExpiresAt.Before(long.ExpiresAt) {
		t.Fatalf("an upload URL asked to last a week expires at %s, the week-long link at %s", upload.ExpiresAt, long.ExpiresAt)
	}
	if status, body, _ := testkit.Get(t, long.Url, nil); status != http.StatusOK || string(body) != "alpha" {
		t.Fatalf("follow a link: %d %q", status, body)
	}
	head := read(apitypes.PresignVolumeFileRequestMethodHead, nil)
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, head.Url, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ContentLength != int64(len("alpha")) {
		t.Fatalf("HEAD through a link: %d length %d", resp.StatusCode, resp.ContentLength)
	}

	token := long.Url[strings.LastIndex(long.Url, "/")+1:]
	body, signature, _ := strings.Cut(token, ".")
	for name, token := range map[string]string{"forged": body + ".AAAA", "changed": "e30." + signature} {
		if _, err := s.OpenLink(ctx, token, false); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s link: %v, want ErrNotFound", name, err)
		}
	}

	if _, err := s.PresignVolumeFile(ctx, f.ws, "data", apitypes.PresignVolumeFileRequest{
		Path: "missing.txt", Method: apitypes.PresignVolumeFileRequestMethodGet,
	}); !errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "missing.txt") {
		t.Fatalf("a link to a missing file: %v, want ErrNotFound naming the file", err)
	}
	if _, err := s.DeleteVolumeFiles(ctx, f.ws, "data", "a.txt"); err != nil {
		t.Fatal(err)
	}
	putFile(t, s, f, "a.txt", []byte("replaced"))
	if status, body, _ := testkit.Get(t, long.Url, nil); status != http.StatusNotFound {
		t.Errorf("a link to a replaced file: %d %q, want 404", status, body)
	}
	current := read(apitypes.PresignVolumeFileRequestMethodGet, nil)
	if status, body, _ := testkit.Get(t, current.Url, nil); status != http.StatusOK || string(body) != "replaced" {
		t.Fatalf("a new link to the new file: %d %q", status, body)
	}

	if _, err := s.OpenLink(ctx, expiredLink(t, f.cfg.Links.Key, current.Url), false); !errors.Is(err, ErrNotFound) {
		t.Errorf("expired link: %v, want ErrNotFound", err)
	}
	if status, body, _ := testkit.Get(t, current.Url, nil); status != http.StatusOK || string(body) != "replaced" {
		t.Fatalf("an unexpired link beside an expired one: %d %q", status, body)
	}
}

// expiredLink is the token of url as this server signed it when its expiry
// had already passed.
func expiredLink(t *testing.T, key []byte, url string) string {
	t.Helper()
	body, _, _ := strings.Cut(url[strings.LastIndex(url, "/")+1:], ".")
	payload, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(payload, &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["e"]; !ok {
		t.Fatalf("link %s names no expiry", payload)
	}
	fields["e"] = json.RawMessage("1")
	if payload, err = json.Marshal(fields); err != nil {
		t.Fatal(err)
	}
	body = base64.RawURLEncoding.EncodeToString(payload)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(body))
	return body + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
