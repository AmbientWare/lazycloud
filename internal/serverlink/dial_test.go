package serverlink

import (
	"context"
	"errors"
	"sync"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

type tlsHostService struct {
	hostproto.UnimplementedHostServiceServer
}

func (tlsHostService) Enroll(context.Context, *hostproto.EnrollRequest) (*hostproto.EnrollResponse, error) {
	return &hostproto.EnrollResponse{HostId: "h", HostToken: "t"}, nil
}

func TestAHostDialsTheServerWithVerifiedTLS(t *testing.T) {
	t.Parallel()
	caFile, certFile, keyFile := testkit.CertificateFiles(t)
	creds, err := credentials.NewServerTLSFromFile(certFile, keyFile)
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer(grpc.Creds(creds))
	hostproto.RegisterHostServiceServer(server, tlsHostService{})
	lis := testkit.Listen(t)
	var wg sync.WaitGroup
	wg.Go(func() { _ = server.Serve(lis) })
	t.Cleanup(func() { server.Stop(); wg.Wait() })
	address := lis.Addr().String()

	enroll := func(to Server) error {
		conn, err := to.Dial("", nil)
		if err != nil {
			return err
		}
		defer func() { _ = conn.Close() }()
		ctx, cancel := context.WithTimeout(t.Context(), testkit.WaitLimit)
		defer cancel()
		_, err = hostproto.NewHostServiceClient(conn).Enroll(ctx, &hostproto.EnrollRequest{})
		return err
	}
	if err := enroll(Server{Address: address, CA: caFile}); err != nil {
		t.Fatalf("TLS with the server's CA: %v", err)
	}
	if err := enroll(Server{Address: address}); err == nil {
		t.Fatal("TLS without trusting the server's CA succeeded")
	}
	if err := enroll(Server{Address: address, Plaintext: true}); err == nil {
		t.Fatal("plaintext to a TLS listener succeeded")
	}
	if err := enroll(Server{Address: "10.0.0.1:443", Plaintext: true}); !errors.Is(err, errPlaintextRemote) {
		t.Fatalf("plaintext to a remote server: got %v, want errPlaintextRemote", err)
	}
}
