package hostproto_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

// A workload that drops a reused connection unanswered must not get the
// request again, and an empty request reaches it with a known, empty body.
func TestAnEmptyRequestReachesTheWorkloadOnce(t *testing.T) {
	t.Parallel()
	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodDelete, http.MethodPost, http.MethodPut} {
		for _, keyed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s keyed=%t", method, keyed), func(t *testing.T) {
				t.Parallel()
				var dropped atomic.Int32
				workload := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
						t.Errorf("the empty request arrived with length %d and encoding %v", r.ContentLength, r.TransferEncoding)
					}
					if r.URL.Path == "/drop" {
						dropped.Add(1)
						panic(http.ErrAbortHandler)
					}
				}))
				defer workload.Close()
				client := workload.Client()
				send := func(path string) error {
					req, err := http.NewRequestWithContext(t.Context(), method, workload.URL+path, nil)
					if err != nil {
						t.Fatal(err)
					}
					if keyed {
						req.Header.Set("Idempotency-Key", "k")
					}
					hostproto.WithoutBody(req)
					res, err := client.Do(req)
					if err != nil {
						return err
					}
					return res.Body.Close()
				}
				if err := send("/ok"); err != nil {
					t.Fatal(err)
				}
				if err := send("/drop"); err == nil {
					t.Fatal("a dropped request was answered")
				}
				if n := dropped.Load(); n != 1 {
					t.Fatalf("the workload got the request %d times, want once", n)
				}
			})
		}
	}
}
