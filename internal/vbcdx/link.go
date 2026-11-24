package vbcdx

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"time"
)

// The URI SANs the control plane's certificates carry (vbcdx-tunnel pki.rs).
const (
	ControlURI = "vbcdx:control"
	ServiceURI = "vbcdx:service/dispatch"
)

// Identity is Dispatch's service certificate and the control CA it chains
// to, from `vbcdx-control services add dispatch`.
type Identity struct {
	Cert tls.Certificate
	CA   *x509.Certificate
}

// LoadIdentity reads the chain (the leaf, then the control CA) and the key.
// The leaf must name exactly ServiceURI and chain to the CA.
func LoadIdentity(certFile, keyFile string) (*Identity, error) {
	// Name the file by role, never by path: the path is a setting's value.
	chain, err := os.ReadFile(certFile)
	if err != nil {
		return nil, fmt.Errorf("the service certificate can't be read: %w", pathless(err))
	}
	key, err := os.ReadFile(keyFile)
	if err != nil {
		return nil, fmt.Errorf("the service key can't be read: %w", pathless(err))
	}
	return ParseIdentity(chain, key)
}

// ParseIdentity is LoadIdentity on the files' contents.
func ParseIdentity(chainPEM, keyPEM []byte) (*Identity, error) {
	_, ca, err := ParseChain(chainPEM, ServiceURI)
	if err != nil {
		return nil, err
	}
	cert, err := tls.X509KeyPair(chainPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("service key: %w", err)
	}
	return &Identity{Cert: cert, CA: ca}, nil
}

// ParseChain checks a chain as the control plane issues it: exactly a leaf
// naming only uri, then the control CA that signed it.
func ParseChain(chainPEM []byte, uri string) (leaf, ca *x509.Certificate, err error) {
	var ders [][]byte
	for rest := chainPEM; ; {
		var b *pem.Block
		b, rest = pem.Decode(rest)
		if b == nil {
			break
		}
		if b.Type == "CERTIFICATE" {
			ders = append(ders, b.Bytes)
		}
	}
	if len(ders) != 2 {
		return nil, nil, fmt.Errorf("the certificate file must hold the leaf and the control CA, found %d certificates", len(ders))
	}
	leaf, err = x509.ParseCertificate(ders[0])
	if err != nil {
		return nil, nil, fmt.Errorf("certificate: %w", err)
	}
	ca, err = x509.ParseCertificate(ders[1])
	if err != nil || !ca.IsCA {
		return nil, nil, errors.New("the second certificate must be the control CA")
	}
	if err := leaf.CheckSignatureFrom(ca); err != nil {
		return nil, nil, fmt.Errorf("the certificate isn't signed by the control CA: %w", err)
	}
	if !namesOnly(leaf, uri) {
		return nil, nil, fmt.Errorf("the certificate must name %s and nothing else", uri)
	}
	return leaf, ca, nil
}

// namesOnly reports whether cert's only URI SAN is uri.
func namesOnly(cert *x509.Certificate, uri string) bool {
	return len(cert.URIs) == 1 && cert.URIs[0].String() == uri
}

func (id *Identity) pool() *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(id.CA)
	return p
}

// ServerTLS is the link listener's TLS: TLS 1.3, h2, the service
// certificate, and a client certificate is required that chains to the
// control CA and names exactly vbcdx:control, so a sidecar's or another
// service's certificate (same CA) can't call in.
func (id *Identity) ServerTLS() *tls.Config {
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		NextProtos:   []string{"h2"},
		Certificates: []tls.Certificate{id.Cert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    id.pool(),
		VerifyPeerCertificate: func(_ [][]byte, chains [][]*x509.Certificate) error {
			if len(chains) == 0 || len(chains[0]) == 0 || !namesOnly(chains[0][0], ControlURI) {
				return errors.New("the client certificate is not vbcdx-control's")
			}
			for _, u := range chains[0][0].ExtKeyUsage {
				if u == x509.ExtKeyUsageClientAuth {
					return nil
				}
			}
			return errors.New("the client certificate is not for client auth")
		},
	}
}

// KeysClient fetches the control plane's JWK Set from its tunnel listener,
// presenting the service certificate. The listener's certificate must chain
// to the control CA.
type KeysClient struct {
	url    string
	client *http.Client
}

// MaxKeysBody is the largest key set reply read.
const MaxKeysBody = 64 << 10

// NewKeysClient is a client for the tunnel listener at control
// (https://host:port).
func (id *Identity) NewKeysClient(control *url.URL) *KeysClient {
	return &KeysClient{url: control.String() + "/control/v1/keys", client: id.controlClient()}
}

// controlClient is the one HTTP client Dispatch talks to the control plane
// with, as its service: TLS 1.3 to a server the control CA signed, with the
// service certificate, a timeout, and never a redirect (each hop
// would get the service certificate, and its reply would be taken as the
// control plane's). A 3xx comes back as itself and is refused by the caller.
func (id *Identity) controlClient() *http.Client {
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{
			MinVersion:   tls.VersionTLS13,
			NextProtos:   []string{"h2"},
			RootCAs:      id.pool(),
			Certificates: []tls.Certificate{id.Cert},
		},
		ForceAttemptHTTP2:   true,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	return &http.Client{
		Transport:     tr,
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// Fetch is a RefreshFunc: GET /control/v1/keys, unwrapped from its envelope.
func (k *KeysClient) Fetch(ctx context.Context) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, k.url, nil)
	if err != nil {
		return nil, err
	}
	res, err := k.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, MaxKeysBody+1))
	if err != nil {
		return nil, err
	}
	if len(body) > MaxKeysBody {
		return nil, errors.New("the key set reply is too large")
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the control plane answered %d to the key set", res.StatusCode)
	}
	var env struct {
		OK   bool            `json:"ok"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil || !env.OK || len(env.Data) == 0 {
		return nil, errors.New("the key set reply is not a control plane envelope")
	}
	return env.Data, nil
}

// NewKeyAndCSR makes the service's Ed25519 key and a CSR for
// it, for `vbcdx-control services add dispatch --csr`. The control plane
// signs only the CSR; whatever subject it carries is ignored there.
func NewKeyAndCSR() (keyPEM, csrPEM []byte) {
	// crypto/rand.Reader is the approved DRBG reader even in FIPS-only mode,
	// and an Ed25519 key with an empty template has no error path below.
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	der, _ := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, priv)
	pk, _ := x509.MarshalPKCS8PrivateKey(priv)
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pk}),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
}

// pathless drops the path from an os error, keeping its cause (errors.Is
// still sees fs.ErrNotExist and the like).
func pathless(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}
