package traffictest

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/AmbientWare/lazycloud/internal/testkit"
)

// StoreRequest is a request a store answered: the name its connection asked
// for and the bytes of its body.
type StoreRequest struct {
	Name  string
	Bytes int64
}

// TLSStore serves an object store for names on listener. It answers a request
// with how many bytes it was sent.
func TLSStore(t testing.TB, listener net.Listener, names ...string) (certificate []byte, requests func() []StoreRequest) {
	t.Helper()
	der, private := testkit.Certificate(t, &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA: true, BasicConstraintsValid: true, DNSNames: names,
	}, nil, nil)
	var mu sync.Mutex
	var got []StoreRequest
	server := &http.Server{
		ReadHeaderTimeout: time.Minute,
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: private}}},
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n, _ := io.Copy(io.Discard, r.Body)
			mu.Lock()
			got = append(got, StoreRequest{Name: r.TLS.ServerName, Bytes: n})
			mu.Unlock()
			_, _ = fmt.Fprint(w, n)
		}),
	}
	go func() { _ = server.ServeTLS(listener, "", "") }()
	t.Cleanup(func() { _ = server.Close() })
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), func() []StoreRequest {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(got)
	}
}
