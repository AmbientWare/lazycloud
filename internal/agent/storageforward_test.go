package agent

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

func TestAStartsStorageEndpointsAreTheDestinationsItsContainerIsForwardedFrom(t *testing.T) {
	t.Parallel()
	forward := hostproto.StorageForwardAddress()
	got, err := parseStorageForwards([]string{"Platform.store.test:443", "workspace.store.test:443", "platform.store.test:443", "store.test:9000", "172.17.0.1:23900"})
	if err != nil {
		t.Fatal(err)
	}
	want := storageForwards{
		netip.AddrPortFrom(forward, 443):            {"platform.store.test", "workspace.store.test"},
		netip.AddrPortFrom(forward, 9000):           {"store.test"},
		netip.MustParseAddrPort("172.17.0.1:23900"): nil,
	}
	if len(got) != len(want) {
		t.Fatalf("the endpoints are forwarded from %v, want %v", got, want)
	}
	for at, names := range want {
		if found, ok := got[at]; !ok || !slices.Equal(found, names) {
			t.Fatalf("the endpoints are forwarded from %v, want %v", got, want)
		}
	}
	if hosts, want := got.hosts(), []string{"platform.store.test:" + forward.String(), "store.test:" + forward.String(), "workspace.store.test:" + forward.String()}; !slices.Equal(hosts, want) {
		t.Fatalf("the container's hosts file is given %v, want %v", hosts, want)
	}
	again, err := parseStorageForwards(got.endpoints())
	if err != nil || len(again) != len(got) || !slices.Equal(again.endpoints(), got.endpoints()) {
		t.Fatalf("the endpoints a container's label keeps read back as %v, %v; want %v", again, err, got)
	}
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

// storeResolver answers the names with their addresses and knows no other.
func storeResolver(addresses map[string]netip.Addr) *net.Resolver {
	answer := func(query []byte) []byte {
		var m dnsmessage.Message
		if err := m.Unpack(query); err != nil || len(m.Questions) != 1 {
			return nil
		}
		question := m.Questions[0]
		m.Response, m.Authoritative, m.RecursionAvailable, m.Additionals = true, true, true, nil
		address, known := addresses[strings.TrimSuffix(question.Name.String(), ".")]
		switch {
		case !known:
			m.RCode = dnsmessage.RCodeNameError
		case question.Type == dnsmessage.TypeA:
			m.Answers = []dnsmessage.Resource{{
				Header: dnsmessage.ResourceHeader{Name: question.Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 1},
				Body:   &dnsmessage.AResource{A: address.As4()},
			}}
		}
		packed, err := m.Pack()
		if err != nil {
			return nil
		}
		return packed
	}
	return &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		asking, answering := net.Pipe()
		go func() {
			defer func() { _ = answering.Close() }()
			for {
				var size [2]byte
				if _, err := io.ReadFull(answering, size[:]); err != nil {
					return
				}
				query := make([]byte, binary.BigEndian.Uint16(size[:]))
				if _, err := io.ReadFull(answering, query); err != nil {
					return
				}
				reply := answer(query)
				if reply == nil {
					return
				}
				if _, err := answering.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(reply))), reply...)); err != nil {
					return
				}
			}
		}()
		return asking, nil
	}}
}

type storeRequest struct {
	name  string
	bytes int64
}

// tlsStore serves an object store over TLS on listener, under one
// certificate for every name as a store has for every bucket. It returns
// the certificate and the requests the store has answered.
func tlsStore(t *testing.T, listener net.Listener, names ...string) (certificate []byte, requests func() []storeRequest) {
	t.Helper()
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA: true, BasicConstraintsValid: true, DNSNames: names,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &private.PublicKey, private)
	if err != nil {
		t.Fatal(err)
	}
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
	const platform, customer = "platform.store.test", "customer.store.test"
	listen := func() *net.TCPListener {
		listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = listener.Close() })
		return listener.(*net.TCPListener) //nolint:forcetypeassert // a tcp4 listener
	}
	store := listen()
	// The store answers for the customer's bucket at the address it answers
	// for the platform's, under one certificate.
	certificate, requests := tlsStore(t, store, platform, customer)
	loopback := netip.MustParseAddr("127.0.0.1")
	resolver := storeResolver(map[string]netip.Addr{platform: loopback, customer: loopback})
	port := store.Addr().(*net.TCPAddr).AddrPort().Port() //nolint:forcetypeassert // a tcp4 listener
	forward := listen()
	go func() {
		for {
			conn, err := forward.AcceptTCP()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				_ = forwardStorage(t.Context(), resolver, conn, netip.AddrPortFrom(hostproto.StorageForwardAddress(), port), []string{platform})
			}()
		}
	}()
	trusted := x509.NewCertPool()
	trusted.AppendCertsFromPEM(certificate)
	// The client trusts only the store's certificate, so a request that is
	// answered was read by the store alone.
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
