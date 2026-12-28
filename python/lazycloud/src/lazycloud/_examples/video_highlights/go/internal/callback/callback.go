// Package callback is the webhook your app adds to hear when a highlight run
// finishes.
//
// LazyCloud signs each callback with the workspace's callback signing key. This
// route accepts only callbacks whose signature matches and whose timestamp is
// recent, so the URL can stay public.
package callback

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	lazycloud "github.com/AmbientWare/lazycloud-go"

	"video-highlights/internal/highlights"
)

// SigningKey is the workspace secret LazyCloud signs callbacks with.
const SigningKey = "LAZYCLOUD_CALLBACK_SIGNING_KEY"

const (
	maxBodyBytes = 512 << 10
	maxClockSkew = 5 * time.Minute
)

type event struct {
	TaskID        string `json:"task_id"`
	Status        string `json:"status"`
	AttemptNumber int    `json:"attempt_number"`
	Data          *struct {
		Value highlights.Run `json:"value"`
	} `json:"data"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// New serves POST /video-highlights for callbacks signed with the key.
func New(signingKey string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /video-highlights", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
		if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
			http.Error(w, "callback body too large", http.StatusRequestEntityTooLarge)
			return
		}
		if err != nil {
			http.Error(w, "the body did not arrive", http.StatusBadRequest)
			return
		}
		if !signed(signingKey, body, r.Header.Get("X-Task-Timestamp"), r.Header.Get("X-Task-Signature"), time.Now()) {
			http.Error(w, "signature does not match", http.StatusUnauthorized)
			return
		}
		var received event
		if err := json.Unmarshal(body, &received); err != nil || received.TaskID == "" || received.Status == "" {
			http.Error(w, "not a callback of a highlight run", http.StatusUnprocessableEntity)
			return
		}
		// Your app would store the manifest or notify someone; this prints it.
		fmt.Fprintln(lazycloud.Output(r.Context()), received)
		w.WriteHeader(http.StatusNoContent)
	})
	return mux
}

// signed checks a signature: hex HMAC-SHA256 of the base64 body, a colon and
// the timestamp.
func signed(key string, body []byte, timestamp, signature string, now time.Time) bool {
	seconds, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil || now.Sub(time.Unix(seconds, 0)).Abs() > maxClockSkew {
		return false
	}
	given, err := hex.DecodeString(signature)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(key))
	fmt.Fprintf(mac, "%s:%s", base64.StdEncoding.EncodeToString(body), timestamp)
	return hmac.Equal(given, mac.Sum(nil))
}

func (e event) String() string {
	switch {
	case e.Status == "succeeded" && e.Data != nil:
		run := e.Data.Value
		return fmt.Sprintf("%s: %d clips, %s", run.Manifest.VideoKey, len(run.Manifest.Clips), run.ManifestURL)
	case e.Status == "succeeded":
		return fmt.Sprintf("task %s succeeded; read its result with lazycloud task result", e.TaskID)
	case e.Status == "retry":
		return fmt.Sprintf("task %s attempt %d failed and will retry", e.TaskID, e.AttemptNumber)
	case e.Error != nil:
		return fmt.Sprintf("task %s %s: %s", e.TaskID, e.Status, e.Error.Message)
	}
	return fmt.Sprintf("task %s %s", e.TaskID, e.Status)
}
