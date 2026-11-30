package api

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// testCA is a throwaway CA for these tests only.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	der  []byte
}

func newCA(t *testing.T, name string) *testCA {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := x509.ParseCertificate(der)
	return &testCA{c, key, der}
}

// issue signs a leaf for 127.0.0.1, valid from notBefore to notAfter.
func (ca *testCA) issue(t *testing.T, cn string, usage x509.ExtKeyUsage, notBefore, notAfter time.Time) tls.Certificate {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cn},
		NotBefore: notBefore, NotAfter: notAfter, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{usage}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func writePEM(t *testing.T, path, typ string, der []byte) {
	t.Helper()
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCheckPrivate(t *testing.T) {
	for _, ok := range []string{"10.0.0.5:18153", "192.168.1.2:1", "172.16.5.4:2", "[fd00::1]:3"} {
		if err := CheckPrivate(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"0.0.0.0:1", "[::]:1", "127.0.0.1:1", "[::1]:1", "8.8.8.8:1", "host.example:1", ":1"} {
		if err := CheckPrivate(bad); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

func TestMTLSRefusesClientsWithoutTheCA(t *testing.T) {
	dir := t.TempDir()
	ca, other := newCA(t, "warmpool test CA"), newCA(t, "another CA")
	now := time.Now()
	srv := ca.issue(t, "warmpoold", x509.ExtKeyUsageServerAuth, now.Add(-time.Minute), now.Add(time.Hour))
	keyDER, _ := x509.MarshalECPrivateKey(srv.PrivateKey.(*ecdsa.PrivateKey))
	writePEM(t, filepath.Join(dir, "cert.pem"), "CERTIFICATE", srv.Certificate[0])
	writePEM(t, filepath.Join(dir, "key.pem"), "EC PRIVATE KEY", keyDER)
	writePEM(t, filepath.Join(dir, "ca.pem"), "CERTIFICATE", ca.der)
	cfg, err := mtlsConfig(filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem"), filepath.Join(dir, "ca.pem"))
	if err != nil {
		t.Fatal(err)
	}
	// Loopback for the test only: ListenMTLS itself refuses it.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		_ = http.Serve(tls.NewListener(l, cfg), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) }))
	}()
	defer l.Close()
	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)
	get := func(certs ...tls.Certificate) error {
		c := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{
			RootCAs: roots, Certificates: certs, MinVersion: tls.VersionTLS13}}}
		resp, err := c.Get("https://" + l.Addr().String() + "/")
		if err == nil {
			resp.Body.Close()
		}
		return err
	}
	if err := get(); err == nil {
		t.Error("a client with no certificate got in")
	}
	if err := get(other.issue(t, "scheduler", x509.ExtKeyUsageClientAuth, now.Add(-time.Minute), now.Add(time.Hour))); err == nil {
		t.Error("a client certificate from another CA got in")
	}
	if err := get(ca.issue(t, "scheduler", x509.ExtKeyUsageClientAuth, now.Add(-2*time.Hour), now.Add(-time.Hour))); err == nil {
		t.Error("an expired client certificate got in")
	}
	if err := get(ca.issue(t, "scheduler", x509.ExtKeyUsageClientAuth, now.Add(-time.Minute), now.Add(time.Hour))); err != nil {
		t.Errorf("a valid client certificate was refused: %v", err)
	}
}

func TestHostCheckAllowsTheTLSAddress(t *testing.T) {
	h := Handler(&fakeSvc{}, func() any { return nil }, "10.0.0.5")
	for host, want := range map[string]int{"10.0.0.5:18153": 200, "127.0.0.1": 200, "10.0.0.6:18153": 403, "evil.example": 403} {
		req, _ := http.NewRequest("GET", "/healthz", nil)
		req.Host = host
		rec := &recorder{header: http.Header{}}
		h.ServeHTTP(rec, req)
		if rec.code != want {
			t.Errorf("Host %s: %d, want %d", host, rec.code, want)
		}
	}
}

type recorder struct {
	header http.Header
	code   int
}

func (r *recorder) Header() http.Header { return r.header }
func (r *recorder) Write(b []byte) (int, error) {
	if r.code == 0 {
		r.code = 200
	}
	return len(b), nil
}
func (r *recorder) WriteHeader(c int) { r.code = c }
