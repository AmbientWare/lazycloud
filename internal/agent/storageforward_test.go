package agent

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

func TestAStartRefusesAStorageEndpointItCannotForward(t *testing.T) {
	t.Parallel()
	forward := hostproto.StorageForwardAddress()
	for name, endpoints := range map[string][]string{
		"a name with a space":         {"store test:443"},
		"a name that ends its line":   {"store.test # :443"},
		"no port":                     {"store.test"},
		"port zero":                   {"store.test:0"},
		"an IPv6 address":             {"[fd00::1]:443"},
		"a pod address":               {"198.18.0.7:443"},
		"the forward address":         {forward.String() + ":443"},
		"more than a start may carry": slices.Repeat([]string{"store.test:443"}, maxStorageEndpoints+1),
	} {
		if forwards, err := parseStorageForwards(endpoints); err == nil {
			t.Fatalf("%s was read as %v; want it refused", name, forwards)
		}
	}
}

type storeRequest struct {
	name  string
	bytes int64
}

func tlsStore(t *testing.T, listener net.Listener, names ...string) (certificate []byte, requests func() []storeRequest) {
	t.Helper()
	der, private := mintCertificate(t, &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA: true, BasicConstraintsValid: true, DNSNames: names,
	}, nil, nil)
	var mu sync.Mutex
	var got []storeRequest
	server := &http.Server{
		ReadHeaderTimeout: time.Minute,
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: private}}},
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n, _ := io.Copy(io.Discard, r.Body)
			mu.Lock()
			got = append(got, storeRequest{name: r.TLS.ServerName, bytes: n})
			mu.Unlock()
			_, _ = fmt.Fprint(w, n)
		}),
	}
	go func() { _ = server.ServeTLS(listener, "", "") }()
	t.Cleanup(func() { _ = server.Close() })
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), func() []storeRequest {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(got)
	}
}

func TestAStorageConnectionReachesTheStoreItsHelloNamesAndNoOther(t *testing.T) {
	t.Parallel()
	const platform, customer = "localhost", "customer.store.test"
	listen := func() *net.TCPListener {
		listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = listener.Close() })
		return listener.(*net.TCPListener)
	}
	store := listen()
	certificate, requests := tlsStore(t, store, platform, customer)
	port := store.Addr().(*net.TCPAddr).AddrPort().Port()
	forward := listen()
	go func() {
		for {
			conn, err := forward.AcceptTCP()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				_ = newStoreReach(slog.Default()).forward(t.Context(), conn, netip.AddrPortFrom(hostproto.StorageForwardAddress(), port), []string{platform})
			}()
		}
	}()
	trusted := x509.NewCertPool()
	trusted.AppendCertsFromPEM(certificate)
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp4", forward.Addr().String())
		},
		TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: trusted},
		DisableKeepAlives: true,
	}}
	put := func(name string) (string, error) {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPut, "https://"+net.JoinHostPort(name, strconv.Itoa(int(port)))+"/object", bytes.NewReader([]byte("object")))
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Do(request)
		if err != nil {
			return "", err
		}
		defer func() { _ = response.Body.Close() }()
		body, err := io.ReadAll(response.Body)
		return string(body), err
	}
	if stored, err := put(platform); err != nil || stored != "6" {
		t.Fatalf("a request for the platform's bucket was answered %q, %v; want the store to take its 6 bytes", stored, err)
	}
	if stored, err := put(customer); err == nil {
		t.Fatalf("a request for a customer's bucket was carried to the store and answered %q", stored)
	}
	plain, err := (&net.Dialer{}).DialContext(t.Context(), "tcp4", forward.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = plain.Close() }()
	if _, err := plain.Write([]byte("PUT /object HTTP/1.1\r\nHost: " + platform + "\r\nContent-Length: 0\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	if answer, err := io.ReadAll(plain); err == nil && len(answer) > 0 {
		t.Fatalf("a connection that names no host was answered %q", answer)
	}
	if got, want := requests(), []storeRequest{{name: platform, bytes: 6}}; !slices.Equal(got, want) {
		t.Fatalf("the store answered %v; want only %v", got, want)
	}
}
