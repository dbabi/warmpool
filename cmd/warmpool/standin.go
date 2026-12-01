package main

// The stand-ins of `warmpool isolation -egress` (docs/design/egress.md,
// 4.8): a TLS server for registry.test, the host the proxy allows, and the
// vendor API that agent-gateway sends model calls to. Both listen on
// 127.0.0.1 only; scripts/gateway.json's unsafe_test_hosts point the
// gateway at them.

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	registryHost   = "registry.test"
	registryAddr   = "127.0.0.1:18153"
	vendorAddr     = "127.0.0.1:18154"
	registryURL    = "https://registry.test:18153/token"  // as a guest's probe asks for it
	registryStream = "https://registry.test:18153/stream" // the slow stream, for stall
	vendorText     = "standin-ok"                         // in every answer of the vendor stand-in
)

// keyRe matches a key in the shape of an Anthropic key: a session's key or
// the fake upstream key. The prefix is split, as in internal/egress/key.go,
// so scanners see none here.
var keyRe = regexp.MustCompile("sk-" + "ant-[A-Za-z0-9_-]+")

// redact replaces every key in s with [key], as flag-on.sh does.
func redact(s string) string { return keyRe.ReplaceAllString(s, "[key]") }

// registry is the TLS stand-in for registry.test. Its CA and certificate
// are made at run time, and GET /token answers the run's token.
type registry struct {
	CA    []byte // PEM, for the probes to trust
	Token string
	ln    net.Listener
	srv   *http.Server
}

func startRegistry(addr string) (*registry, error) {
	now := time.Now()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	caTmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "warmpool isolation CA"},
		NotBefore: now.Add(-24 * time.Hour), NotAfter: now.Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	ca, err := x509.ParseCertificate(caDER)
	if err != nil {
		return nil, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: registryHost},
		DNSNames: []string{registryHost}, NotBefore: caTmpl.NotBefore, NotAfter: caTmpl.NotAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	ln, err := tls.Listen("tcp", addr, &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}})
	if err != nil {
		return nil, err
	}
	r := &registry{CA: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), Token: token(), ln: ln}
	fill := make([]byte, 64<<10) // bodies of /bytes and /stream: random, so nothing on the way compresses them
	rand.Read(fill)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /token", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, r.Token) })
	// n bytes, for throughput (10.3).
	mux.HandleFunc("GET /bytes", func(w http.ResponseWriter, q *http.Request) {
		n, err := strconv.ParseInt(q.URL.Query().Get("n"), 10, 64)
		if err != nil || n < 0 || n > 64<<30 {
			http.Error(w, "want n, 0 to 64 GiB", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Length", strconv.FormatInt(n, 10))
		for n > 0 {
			k, err := w.Write(fill[:min(n, int64(len(fill)))])
			if err != nil {
				return
			}
			n -= int64(k)
		}
	})
	// 16 KiB every 10 ms for at most 5 minutes, for a tunnel across a snapshot (10.6).
	mux.HandleFunc("GET /stream", func(w http.ResponseWriter, q *http.Request) {
		rc := http.NewResponseController(w)
		for end := time.Now().Add(5 * time.Minute); time.Now().Before(end); {
			if _, err := w.Write(fill[:16<<10]); err != nil || rc.Flush() != nil {
				return
			}
			select {
			case <-q.Context().Done():
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	})
	// No idle timeout: a probe's tunnel stays open until its VM is destroyed.
	// Handshakes the proxy cut short (sni_mismatch) are not logged.
	r.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second, ErrorLog: log.New(io.Discard, "", 0)}
	go r.srv.Serve(ln)
	return r, nil
}

func (r *registry) Addr() string { return r.ln.Addr().String() }
func (r *registry) Close()       { r.srv.Close() }

// vendor is the stand-in for the Anthropic API. It answers a model call
// that carries the fake upstream key, and counts what the gateway sent it,
// never the key itself.
type vendor struct {
	key string
	ln  net.Listener
	srv *http.Server

	mu   sync.Mutex
	seen vendorSeen
}

// vendorSeen counts the stand-in's requests.
type vendorSeen struct {
	Requests    int `json:"requests"`
	UpstreamKey int `json:"upstream_key"` // x-api-key was the fake upstream key
	Placeholder int `json:"placeholder"`  // some other key was in the request: a header, the URL or the body
}

func startVendor(addr, key string) (*vendor, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	v := &vendor{key: key, ln: ln}
	v.srv = &http.Server{Handler: http.HandlerFunc(v.serve), ReadHeaderTimeout: 10 * time.Second}
	go v.srv.Serve(ln)
	return v, nil
}

func (v *vendor) Addr() string { return v.ln.Addr().String() }
func (v *vendor) Close()       { v.srv.Close() }

// Seen returns the counts so far.
func (v *vendor) Seen() vendorSeen {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.seen
}

func (v *vendor) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	parts := []string{r.URL.String(), string(body)}
	for k, vs := range r.Header {
		parts = append(parts, k+": "+strings.Join(vs, ", "))
	}
	other := false
	for _, p := range parts {
		for _, k := range keyRe.FindAllString(p, -1) {
			other = other || k != v.key
		}
	}
	ok := r.Header.Get("X-Api-Key") == v.key
	v.mu.Lock()
	v.seen.Requests++
	if ok {
		v.seen.UpstreamKey++
	}
	if other {
		v.seen.Placeholder++
	}
	v.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method != http.MethodPost || r.URL.Path != "/v1/messages":
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"type":"error","error":{"type":"not_found_error","message":"stand-in: no such route"}}`)
	case !ok:
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"type":"error","error":{"type":"authentication_error","message":"stand-in: not the upstream key"}}`)
	default:
		io.WriteString(w, `{"type":"message","id":"msg_standin","role":"assistant","model":"claude-opus-5-5",`+
			`"content":[{"type":"text","text":"`+vendorText+`"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
	}
}
