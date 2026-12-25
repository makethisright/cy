// Package edge implements the mTLS 1.3 + ML-KEM + ML-DSA-87 yamux backhaul
// between an internal cradle host and a remote edge proxy.
package edge

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// ALPN is the application protocol used to demux edge tunnels on port 443.
const ALPN = "cyac-edge/1"

// pqcCurves restricts TLS 1.3 key exchange to hybrid post-quantum ML-KEM groups.
var pqcCurves = []tls.CurveID{
	tls.SecP384r1MLKEM1024,
	tls.X25519MLKEM768,
	tls.SecP256r1MLKEM768,
}

// Identity is a node's self-signed TLS certificate and SPKI pin.
type Identity struct {
	Cert tls.Certificate
	Pin  string
	Hash [32]byte
}

// checkPublicKey enforces the edge key policy (NIST Level 3+ / 192-bit floor):
// allows ML-DSA-65/87, ECDSA P-384+, and unknown future crypto/x509 key types.
func checkPublicKey(pub crypto.PublicKey) error {
	switch k := pub.(type) {
	case *mldsa.PublicKey:
		if k.Parameters() == mldsa.MLDSA44() {
			return errors.New("ML-DSA-44 is disallowed; use ML-DSA-65 or ML-DSA-87")
		}
	case *ecdsa.PublicKey:
		if k.Curve == nil || k.Curve.Params().BitSize < elliptic.P384().Params().BitSize {
			return fmt.Errorf("ECDSA curve %v is disallowed; use P-384 or stronger", k.Curve)
		}
	case ed25519.PublicKey:
		return errors.New("Ed25519 is disallowed; use ML-DSA-65+ or ECDSA P-384+")
	case *rsa.PublicKey:
		return errors.New("RSA is disallowed; use ML-DSA-65+ or ECDSA P-384+")
	}
	return nil
}

func newIdentity(key crypto.Signer) (*Identity, error) {
	if key == nil {
		return nil, errors.New("nil signing key")
	}
	pub := key.Public()
	if err := checkPublicKey(pub); err != nil {
		return nil, err
	}
	spki, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return nil, fmt.Errorf("marshal SPKI: %w", err)
	}
	sum := sha256.Sum256(spki)
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, fmt.Errorf("serial: %w", err)
	}
	now := time.Now().Add(-time.Hour)
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "cradle-edge"},
		NotBefore:             now,
		NotAfter:              now.AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, key)
	if err != nil {
		return nil, fmt.Errorf("create certificate: %w", err)
	}
	return &Identity{
		Cert: tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key},
		Pin:  formatPin(sum),
		Hash: sum,
	}, nil
}

func generateIdentity() (*Identity, error) {
	key, err := mldsa.GenerateKey(mldsa.MLDSA87())
	if err != nil {
		return nil, fmt.Errorf("generate ML-DSA-87 key: %w", err)
	}
	return newIdentity(key)
}

// GenerateKeyFile generates a new ML-DSA-87 private key and writes it as
// PKCS#8 PEM to path (mode 0600). It fails if path exists unless force is true.
func GenerateKeyFile(path string, force bool) (*Identity, error) {
	id, err := generateIdentity()
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(id.Cert.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("marshal private key: %w", err)
	}
	block := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	flags := os.O_CREATE | os.O_WRONLY | os.O_EXCL
	if force {
		flags = os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	}
	f, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		return nil, err
	}
	err = f.Chmod(0o600)
	if err == nil {
		_, err = f.Write(block)
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return nil, err
	}
	return id, nil
}

// LoadIdentity reads a PKCS#8 private key PEM from path and enforces checkPublicKey.
func LoadIdentity(path string) (*Identity, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, fmt.Errorf("%s: no PEM block found", path)
	}
	raw, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%s: parse private key: %w", path, err)
	}
	key, ok := raw.(crypto.Signer)
	if !ok {
		return nil, fmt.Errorf("%s: key type %T does not implement crypto.Signer", path, raw)
	}
	return newIdentity(key)
}

func formatPin(sum [32]byte) string {
	return "sha256/" + base64.StdEncoding.EncodeToString(sum[:])
}

// ParsePin parses a "sha256/<base64>" SPKI pin.
func ParsePin(s string) ([32]byte, error) {
	var out [32]byte
	b64, ok := strings.CutPrefix(strings.TrimSpace(s), "sha256/")
	if !ok || b64 == "" {
		return out, fmt.Errorf("invalid pin %q: want sha256/<base64>", s)
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		raw, err = base64.RawStdEncoding.DecodeString(b64)
	}
	if err != nil {
		return out, fmt.Errorf("invalid pin %q: %w", s, err)
	}
	if len(raw) != sha256.Size {
		return out, fmt.Errorf("invalid pin %q: got %d bytes, want %d", s, len(raw), sha256.Size)
	}
	copy(out[:], raw)
	return out, nil
}

func pinOfCert(rawCert []byte) ([32]byte, error) {
	var zero [32]byte
	cert, err := x509.ParseCertificate(rawCert)
	if err != nil {
		return zero, err
	}
	if err := checkPublicKey(cert.PublicKey); err != nil {
		return zero, err
	}
	return sha256.Sum256(cert.RawSubjectPublicKeyInfo), nil
}

func pqcTLSConfig(id *Identity, allowed [][32]byte) *tls.Config {
	return &tls.Config{
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: pqcCurves,
		NextProtos:       []string{ALPN},
		Certificates:     []tls.Certificate{id.Cert},
		VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			if len(rawCerts) == 0 {
				return errors.New("missing peer certificate")
			}
			got, err := pinOfCert(rawCerts[0])
			if err != nil {
				return err
			}
			for _, want := range allowed {
				if subtle.ConstantTimeCompare(got[:], want[:]) == 1 {
					return nil
				}
			}
			return fmt.Errorf("unknown peer pin %s", formatPin(got))
		},
	}
}

// ServerTLSConfig builds a PQC-only TLS 1.3 server config authenticating peers by SPKI pin.
func ServerTLSConfig(id *Identity, peers map[string][32]byte) *tls.Config {
	cfg := pqcTLSConfig(id, slices.Collect(maps.Values(peers)))
	cfg.ClientAuth = tls.RequireAnyClientCert
	return cfg
}

// ClientTLSConfig builds a PQC-only TLS 1.3 client config pinned to serverPin.
func ClientTLSConfig(id *Identity, serverName string, serverPin [32]byte) *tls.Config {
	cfg := pqcTLSConfig(id, [][32]byte{serverPin})
	cfg.ServerName = serverName
	cfg.InsecureSkipVerify = true // peer identity is pinned by SPKI SHA-256 above
	return cfg
}

// PeerName identifies which configured peer authenticated conn.
func PeerName(conn *tls.Conn, peers map[string][32]byte) (string, bool) {
	st := conn.ConnectionState()
	if len(st.PeerCertificates) == 0 {
		return "", false
	}
	got := sha256.Sum256(st.PeerCertificates[0].RawSubjectPublicKeyInfo)
	for name, want := range peers {
		if subtle.ConstantTimeCompare(got[:], want[:]) == 1 {
			return name, true
		}
	}
	return "", false
}
