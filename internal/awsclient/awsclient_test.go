package awsclient_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"testing"

	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/AmbientWare/lazycloud/internal/awsclient"
)

// closesThenDrains does to a request body what happens when a response
// arrives before net/http has finished sending: the SDK closes the body,
// then net/http copies what is left of it.
type closesThenDrains struct{ drained error }

func (c *closesThenDrains) Do(r *http.Request) (*http.Response, error) {
	_ = r.Body.Close()
	_, c.drained = io.Copy(io.Discard, r.Body)
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
}

func TestABodyTheSDKClosedMidSendDrainsWithoutAnError(t *testing.T) {
	t.Parallel()
	request, err := smithyhttp.NewStackRequest().(*smithyhttp.Request).SetStream(bytes.NewReader([]byte("Action=DescribeInstances")))
	if err != nil {
		t.Fatal(err)
	}
	transport := &closesThenDrains{}
	resp, err := awsclient.ReadOnlyBodies(transport).Do(request.Build(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if transport.drained != nil {
		t.Fatalf("draining the closed body: %v; net/http would close the connection", transport.drained)
	}
}
