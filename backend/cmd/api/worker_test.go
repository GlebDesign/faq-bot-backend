package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"faqbot/backend/internal/config"
	"faqbot/backend/internal/repository"
)

func TestWorkerTLSRequiresExactDNSSAN(t *testing.T) {
	now := time.Now()
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		KeyUsage: x509.KeyUsageCertSign, IsCA: true, BasicConstraintsValid: true,
	}
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	issue := func(serial int64, usage x509.ExtKeyUsage, names ...string) tls.Certificate {
		t.Helper()
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		leaf := &x509.Certificate{
			SerialNumber: big.NewInt(serial), NotBefore: ca.NotBefore, NotAfter: ca.NotAfter,
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage}, DNSNames: names,
		}
		der, err := x509.CreateCertificate(rand.Reader, leaf, ca, pub, key)
		if err != nil {
			t.Fatal(err)
		}
		return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}
	}

	serverCert := issue(2, x509.ExtKeyUsageServerAuth, "worker-api.internal")
	serverKey, err := x509.MarshalPKCS8PrivateKey(serverCert.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, file := range []struct {
		name, kind string
		der        []byte
	}{
		{"client-ca.crt", "CERTIFICATE", caDER},
		{"server.crt", "CERTIFICATE", serverCert.Certificate[0]},
		{"server.key", "PRIVATE KEY", serverKey},
	} {
		if err := os.WriteFile(filepath.Join(dir, file.name), pem.EncodeToMemory(&pem.Block{Type: file.kind, Bytes: file.der}), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const workerName = "index-worker.internal"
	server, done, err := startWorkerServer(config.Config{
		AIWorkerListenAddr: "127.0.0.1:0", AIWorkerTLSDir: dir, AIWorkerDNSName: workerName,
	}, repository.NewDocumentUploads(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = server.Close()
		<-done
	}()

	root, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(root)
	for _, tc := range []struct {
		name  string
		cert  []tls.Certificate
		allow bool
	}{
		{name: "worker", cert: []tls.Certificate{issue(3, x509.ExtKeyUsageClientAuth, workerName)}, allow: true},
		{name: "different-service", cert: []tls.Certificate{issue(4, x509.ExtKeyUsageClientAuth, "other.internal")}},
		{name: "wildcard", cert: []tls.Certificate{issue(5, x509.ExtKeyUsageClientAuth, "*.internal")}},
		{name: "no-certificate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transport := &http.Transport{TLSClientConfig: &tls.Config{
				RootCAs: roots, ServerName: "worker-api.internal", Certificates: tc.cert, MinVersion: tls.VersionTLS12,
			}}
			defer transport.CloseIdleConnections()
			client := &http.Client{Transport: transport, Timeout: 3 * time.Second}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+server.Addr+"/internal/v1/document-jobs/bad/original", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := client.Do(req)
			if resp != nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
			if tc.allow {
				if err != nil || resp.StatusCode != http.StatusBadRequest {
					t.Fatalf("worker not accepted: %v", err)
				}
			} else if err == nil {
				t.Fatal("unauthorized certificate accepted")
			}
		})
	}
}
