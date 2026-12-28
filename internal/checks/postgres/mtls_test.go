package postgres

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Allan-Nava/checkfleet/internal/engine"
	"github.com/jackc/pgx/v5"
)

// writeClientPair generates a throwaway client certificate and key and returns
// their paths, plus the CA file (self-signed, so the same cert serves as CA).
func writeClientPair(t *testing.T) (certPath, keyPath string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "checkfleet"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1)},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certPath = filepath.Join(dir, "client.crt")
	keyPath = filepath.Join(dir, "client.key")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}

// TestDSNCarriesTheClientCertificate documents and verifies why the postgres
// module has no `client_cert` config key of its own (CF-183): the DSN already
// carries mTLS through the libpq-compatible parameters pgx understands, so
// adding a second way to say the same thing would be a knob that can disagree
// with the one already there.
//
// Asserted rather than assumed, and on a real handshake: since 5.14 pgx loads the
// files when the server asks for them, so the parsed config no longer shows them.
func TestDSNCarriesTheClientCertificate(t *testing.T) {
	cert, key := writeClientPair(t)
	pair, err := tls.LoadX509KeyPair(cert, key)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// As much of PostgreSQL as the question needs: accept the SSLRequest, demand a
	// client certificate, note it, hang up.
	type result struct {
		der []byte
		err error
	}
	seen := make(chan result, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			seen <- result{err: err}
			return
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.ReadFull(conn, make([]byte, 8)); err != nil {
			seen <- result{err: err}
			return
		}
		if _, err := conn.Write([]byte("S")); err != nil {
			seen <- result{err: err}
			return
		}
		srv := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{pair}, ClientAuth: tls.RequireAnyClientCert})
		if err := srv.HandshakeContext(ctx); err != nil {
			seen <- result{err: err}
			return
		}
		seen <- result{der: srv.ConnectionState().PeerCertificates[0].Raw}
	}()

	dsn := fmt.Sprintf("host=127.0.0.1 port=%d user=checkfleet dbname=postgres sslmode=verify-full"+
		" sslcert=%s sslkey=%s sslrootcert=%s", ln.Addr().(*net.TCPAddr).Port, cert, key, cert)
	if _, err := pgxConnect(ctx, engine.PostgresTarget{DSN: dsn}); err == nil {
		t.Error("a server that hangs up after the handshake cannot be a connection")
	}
	select {
	case got := <-seen:
		if got.err != nil {
			t.Fatalf("no client certificate reached the server: %v", got.err)
		}
		if !bytes.Equal(got.der, pair.Certificate[0]) {
			t.Error("the certificate presented is not the one of the DSN")
		}
	case <-ctx.Done():
		t.Fatal("pgx never connected")
	}
}

// TestDSNWithoutCertificatesStillParses — the ordinary case must not regress
// while the mTLS one is supported.
func TestDSNWithoutCertificatesStillParses(t *testing.T) {
	cfg, err := pgx.ParseConfig("host=db.example user=checkfleet dbname=postgres sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TLSConfig != nil {
		t.Error("sslmode=disable should not build a TLS config")
	}
}
