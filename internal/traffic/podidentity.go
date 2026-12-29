package traffic

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"fmt"
	"math/big"
	"time"
)

const podCertificateName = "pod-endpoint.lazycloud.internal"

// PodIdentity is what other hosts know a host's pod endpoint by: a
// certificate in DER and its key in PKCS #8.
type PodIdentity struct {
	Certificate []byte `json:"certificate"`
	Key         []byte `json:"key"`
}

// NewPodIdentity makes an identity for a host that has none.
func NewPodIdentity() (PodIdentity, error) {
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return PodIdentity{}, fmt.Errorf("make the pod endpoint's key: %w", err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().AddDate(10, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{podCertificateName},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &private.PublicKey, private)
	if err != nil {
		return PodIdentity{}, fmt.Errorf("make the pod endpoint's certificate: %w", err)
	}
	key, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		return PodIdentity{}, fmt.Errorf("encode the pod endpoint's key: %w", err)
	}
	return PodIdentity{Certificate: der, Key: key}, nil
}
