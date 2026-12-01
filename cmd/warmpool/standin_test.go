package main

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/dbabi/warmpool/internal/egress"
)

func TestRegistry(t *testing.T) {
	r, err := startRegistry("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(r.CA) {
		t.Fatal("no CA certificate")
	}
	get := func(name string, roots *x509.CertPool) (string, error) {
		c, err := tls.Dial("tcp", r.Addr(), &tls.Config{ServerName: name, RootCAs: roots})
		if err != nil {
			return "", err
		}
		defer c.Close()
		status, body, err := get(c, name, "/token")
		if err == nil && status != 200 {
			t.Errorf("status %d", status)
		}
		return body, err
	}
	if body, err := get(registryHost, roots); err != nil || body != r.Token || len(r.Token) != 16 {
		t.Fatalf("token %q, %v; want %q", body, err, r.Token)
	}
	if _, err := get("other.test", roots); err == nil {
		t.Error("the certificate passed for other.test")
	}
	if _, err := get(registryHost, x509.NewCertPool()); err == nil {
		t.Error("the certificate passed without the run's CA")
	}
	hc := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{ServerName: registryHost, RootCAs: roots}}}
	resp, err := hc.Get("https://" + r.Addr() + "/bytes?n=200000")
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := io.Copy(io.Discard, resp.Body); n != 200000 || resp.ContentLength != 200000 {
		t.Errorf("/bytes: %d bytes, Content-Length %d", n, resp.ContentLength)
	}
	resp.Body.Close()
	if resp, err := hc.Get("https://" + r.Addr() + "/bytes?n=-1"); err != nil || resp.StatusCode != 400 {
		t.Errorf("/bytes?n=-1: %v %v", resp, err)
	}
	resp, err = hc.Get("https://" + r.Addr() + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if n, _ := io.CopyN(io.Discard, resp.Body, 5*16<<10); n != 5*16<<10 || time.Since(start) < 30*time.Millisecond {
		t.Errorf("/stream: %d bytes in %v; want 16 KiB every 10 ms", n, time.Since(start))
	}
	resp.Body.Close()
}

func TestVendor(t *testing.T) {
	key, placeholder := egress.Mint(), egress.Mint()
	v, err := startVendor("127.0.0.1:0", key)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	call := func(path, apiKey, body string, h ...string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, "http://"+v.Addr()+path, strings.NewReader(body))
		req.Header.Set("X-Api-Key", apiKey)
		for i := 0; i+1 < len(h); i += 2 {
			req.Header.Set(h[i], h[i+1])
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if strings.Contains(string(b), key) {
			t.Fatal("the stand-in quoted the key")
		}
		return resp.StatusCode, string(b)
	}
	if st, body := call("/v1/messages", key, modelCall); st != 200 || !strings.Contains(body, vendorText) {
		t.Fatalf("%d %s", st, body)
	}
	if s := v.Seen(); s != (vendorSeen{Requests: 1, UpstreamKey: 1}) {
		t.Fatalf("seen %+v", s)
	}
	for _, c := range []struct {
		apiKey, body string
		h            []string
	}{
		{key, modelCall, []string{"Authorization", "Bearer " + placeholder}},
		{key, strings.Replace(modelCall, "hi", placeholder, 1), nil},
		{placeholder, modelCall, nil},
	} {
		call("/v1/messages", c.apiKey, c.body, c.h...)
	}
	if st, _ := call("/v1/messages", "", modelCall); st != 401 {
		t.Errorf("no key: %d", st)
	}
	if st, _ := call("/v1/models", key, ""); st != 404 {
		t.Errorf("another route: %d", st)
	}
	if s := v.Seen(); s != (vendorSeen{Requests: 6, UpstreamKey: 4, Placeholder: 3}) {
		t.Fatalf("seen %+v, want 6 requests, 4 with the upstream key, 3 with a placeholder", s)
	}
}

func TestRedact(t *testing.T) {
	k := egress.Mint()
	if got := redact("a " + k + " b"); got != "a [key] b" {
		t.Fatalf("%q", got)
	}
}
