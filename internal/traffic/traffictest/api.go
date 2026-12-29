package traffictest

import (
	"fmt"
	"net/http"

	"google.golang.org/grpc"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

const Answered = "answered"

type API struct {
	hostproto.UnimplementedHostServiceServer
	Asked chan *hostproto.APIRequestHead
	// Answer is closed for the calls to be answered.
	Answer chan struct{}
}

func NewAPI() *API {
	return &API{Asked: make(chan *hostproto.APIRequestHead, 64), Answer: make(chan struct{})}
}

func (a *API) Register(server grpc.ServiceRegistrar) {
	hostproto.RegisterHostServiceServer(server, a)
}

func (a *API) ContainerAPI(stream grpc.BidiStreamingServer[hostproto.APIRequest, hostproto.APIResponse]) error {
	first, err := stream.Recv()
	if err != nil {
		return fmt.Errorf("receive the call's head: %w", err)
	}
	a.Asked <- first.GetHead()
	select {
	case <-a.Answer:
	case <-stream.Context().Done():
		return nil
	}
	if err := stream.Send(&hostproto.APIResponse{Head: &hostproto.ResponseHead{Status: http.StatusOK}, Body: []byte(Answered)}); err != nil {
		return fmt.Errorf("answer the call: %w", err)
	}
	return nil
}
