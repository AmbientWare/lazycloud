package edge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strconv"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

const (
	podTicketLifetime     = 30 * time.Second
	maxPodRelays          = 1024
	maxWorkspacePodRelays = 128
)

func (e *Edge) portTunnel(ctx context.Context, host, container uuid.UUID, port int) (io.ReadWriteCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://container/ports/"+strconv.Itoa(port), http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("build the tunnel request: %w", err)
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", TunnelProtocol)
	resp, err := e.RoundTrip(ctx, host, container, req)
	if err != nil {
		return nil, err
	}
	tunnel, ok := resp.Body.(io.ReadWriteCloser)
	if resp.StatusCode != http.StatusSwitchingProtocols || !ok {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("%w: the container refused a tunnel to port %d (%d)", ErrContainerUnreachable, port, resp.StatusCode)
	}
	return tunnel, nil
}

func (s *Server) ConnectPod(stream grpc.BidiStreamingServer[hostproto.PodConnectUp, hostproto.PodConnectDown]) error {
	e := s.edge
	ctx := stream.Context()
	host, err := s.host(ctx)
	if err != nil {
		return err
	}
	first, err := stream.Recv()
	if err != nil {
		return fmt.Errorf("receive the pod connection: %w", err)
	}
	connect := first.GetConnect()
	dialer, dialerErr := uuid.Parse(connect.GetContainerId())
	address, addressErr := netip.ParseAddr(connect.GetAddress())
	port := int(connect.GetPort())
	if connect == nil || dialerErr != nil || addressErr != nil || port < 1 || port > 65535 {
		return status.Error(codes.InvalidArgument, "the first message must name a container, a pod address and a port")
	}
	target, err := resolved(ctx, func(ctx context.Context) (podTarget, error) {
		pod, err := e.execution.PodConnection(ctx, compute.HostID(host), execution.ContainerID(dialer), address)
		if err != nil {
			return podTarget{}, err
		}
		return podTarget{
			workspace: pod.Workspace, workload: pod.Workload, release: &pod.Release, port: port, spec: pod.Spec, refusal: pod.Refusal,
		}.exposing(execution.PodPorts(pod.Spec))
	})
	if err != nil {
		return podConnectError(err)
	}
	workspace := target.workspace
	container, podHost, err := e.podContainer(ctx, &target, time.Now().Add(podConnectTimeout))
	if err != nil {
		return podConnectError(err)
	}
	defer e.holds.hold(uuid.UUID(container))()
	route := &hostproto.PodRoute{ContainerId: container.String()}
	if podHost != host {
		endpoint, reachable, err := e.execution.PodEndpoint(ctx, compute.HostID(host), compute.HostID(podHost))
		if err != nil {
			return podConnectError(err)
		}
		if reachable {
			route.Address, route.Certificate = endpoint.Address, endpoint.Certificate
			route.Ticket = hostproto.SignPodTicket(e.podTicketKey, uuid.UUID(container), uuid.UUID(workspace), uint16(port), time.Now().Add(podTicketLifetime))
		}
	}
	if err := stream.Send(&hostproto.PodConnectDown{Body: &hostproto.PodConnectDown_Route{Route: route}}); err != nil {
		return fmt.Errorf("send the pod route: %w", err)
	}
	up := make(chan *hostproto.PodConnectUp)
	received := make(chan error, 1)
	// Recv returns once this handler does.
	go hostproto.Pump(ctx, stream.Recv, up, received)
	select {
	case <-e.hosts.shut:
		return status.Error(codes.Unavailable, "the server is shutting down")
	case err := <-received:
		return podCallEnd(err)
	case msg := <-up:
		if msg.GetRelay() == nil {
			return status.Error(codes.InvalidArgument, "only a relay may follow the route")
		}
	}
	if !e.podRelays.Take(workspace, maxPodRelays, maxWorkspacePodRelays) {
		return status.Error(codes.ResourceExhausted, "the server relays as many pod connections as it or the workspace may have")
	}
	defer e.podRelays.Give(workspace)
	tunnel, err := e.portTunnel(ctx, podHost, uuid.UUID(container), port)
	if err != nil {
		return podConnectError(err)
	}
	podEnded := make(chan error, 1)
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		err := hostproto.SendChunks(tunnel, hostproto.ForwardChunk, func(chunk []byte) error {
			return stream.Send(&hostproto.PodConnectDown{Body: &hostproto.PodConnectDown_Data{Data: chunk}})
		})
		if err == nil {
			err = stream.Send(&hostproto.PodConnectDown{Body: &hostproto.PodConnectDown_End{End: &hostproto.End{}}})
		}
		podEnded <- err
	}()
	defer func() {
		_ = tunnel.Close()
		<-sent
	}()
	for dialerDone, podDone := false, false; !dialerDone || !podDone; {
		select {
		case <-e.hosts.shut:
			return status.Error(codes.Unavailable, "the server is shutting down")
		case err := <-received:
			return podCallEnd(err)
		case err := <-podEnded:
			if err != nil {
				return nil
			}
			podDone = true
		case msg := <-up:
			switch body := msg.GetBody().(type) {
			case *hostproto.PodConnectUp_Data:
				if _, err := tunnel.Write(body.Data); err != nil {
					return nil
				}
			case *hostproto.PodConnectUp_End:
				if half, ok := tunnel.(interface{ CloseWrite() error }); ok {
					_ = half.CloseWrite()
				}
				dialerDone = true
			default:
				return status.Error(codes.InvalidArgument, "only data may follow a relay")
			}
		}
	}
	return nil
}

func podCallEnd(err error) error {
	if errors.Is(err, io.EOF) || status.Code(err) == codes.Canceled {
		return nil
	}
	return fmt.Errorf("receive from the agent: %w", err)
}

func podConnectError(err error) error {
	switch {
	case errors.Is(err, execution.ErrNotFound), errors.Is(err, errPortNotExposed), podRefused(err):
		return status.Error(codes.NotFound, "no pod of the workspace takes connections on that port")
	case errors.Is(err, execution.ErrNetworkLimited):
		return status.Error(codes.PermissionDenied, err.Error())
	case errors.Is(err, errPodNotReady), errors.Is(err, errPodStartFailed), errors.Is(err, ErrContainerUnreachable):
		return status.Error(codes.Unavailable, err.Error())
	case apitypes.CodeOf(err) != apitypes.Internal:
		return status.Error(codes.FailedPrecondition, err.Error())
	}
	return fmt.Errorf("connect to the pod: %w", err)
}
