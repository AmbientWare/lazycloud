// Package awsclient holds what every AWS SDK client in this module needs
// and the SDK does not provide.
package awsclient

import (
	"io"
	"net/http"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
)

// Throttled reports whether AWS refused a request for arriving too fast. It
// did none of the work asked for.
func Throttled(err error) bool {
	return retry.ThrottleErrorCode{Codes: retry.DefaultThrottleErrorCodes}.IsErrorThrottle(err) == aws.TrueTernary
}

// Doer is the HTTP client every AWS service's options take.
type Doer interface {
	Do(*http.Request) (*http.Response, error)
}

// ReadOnlyBodies sends each request through next with a body that offers
// Read and Close alone. Set it as the last option of every AWS client.
//
// The SDK closes a request body once the response headers arrive, while
// net/http may still be checking that body for bytes past Content-Length.
// The closed body's WriteTo answers io.EOF (aws/smithy-go#751), which
// net/http takes for a failed write, and it closes the connection under
// the response. Read ends the same check cleanly.
func ReadOnlyBodies(next Doer) Doer {
	return readOnlyBodies{next}
}

type readOnlyBodies struct{ next Doer }

func (c readOnlyBodies) Do(r *http.Request) (*http.Response, error) {
	if r.Body == nil || r.Body == http.NoBody {
		return c.next.Do(r)
	}
	sent := *r
	sent.Body = struct{ io.ReadCloser }{r.Body}
	return c.next.Do(&sent)
}
