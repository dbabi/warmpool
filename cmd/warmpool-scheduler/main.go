// Command warmpool-scheduler places sessions on several warmpoold hosts
// (#42; DECISIONS.md, "Several hosts"). It serves the session API on a
// Unix socket (and optionally on loopback TCP), and reaches each host's
// -listen-tls listener with its own client certificate.
//
//	warmpool-scheduler -hosts a=https://10.0.0.5:18153,b=https://10.0.0.6:18153 \
//	    -tls-cert sched.pem -tls-key sched-key.pem -tls-ca hosts-ca.pem
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/dbabi/warmpool/internal/api"
	"github.com/dbabi/warmpool/internal/sched"
)

func main() {
	var (
		sock    = flag.String("socket", "/run/warmpool/scheduler.sock", "API Unix socket (mode 0600)")
		tcp     = flag.String("listen", "", "optional extra TCP listener, loopback only")
		hostsF  = flag.String("hosts", "", "warmpoold hosts as name=https://ip:port,name=https://ip:port")
		cert    = flag.String("tls-cert", "", "this scheduler's client certificate (PEM)")
		key     = flag.String("tls-key", "", "its key (PEM)")
		ca      = flag.String("tls-ca", "", "the CA of the hosts' server certificates (PEM)")
		defTmpl = flag.String("template", "base", "what an empty template means: the hosts' -template")
	)
	flag.Parse()
	hosts, err := parseHosts(*hostsF)
	if err != nil {
		log.Fatal(err)
	}
	if *tcp != "" {
		if err := api.CheckLoopback(*tcp); err != nil {
			log.Fatal(err)
		}
	}
	client, err := mtlsClient(*cert, *key, *ca)
	if err != nil {
		log.Fatal(err)
	}
	s, err := sched.New(client, *defTmpl, hosts)
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go s.Run(ctx)
	if err := os.MkdirAll(filepath.Dir(*sock), 0o700); err != nil {
		log.Fatal(err)
	}
	_ = os.Remove(*sock)
	old := syscall.Umask(0o177)
	ul, err := net.Listen("unix", *sock)
	syscall.Umask(old)
	if err != nil {
		log.Fatal(err)
	}
	ls := []net.Listener{ul}
	if *tcp != "" {
		tl, err := net.Listen("tcp", *tcp)
		if err != nil {
			log.Fatal(err)
		}
		ls = append(ls, tl)
	}
	log.Printf("scheduling over %d hosts; serving on unix:%s", len(hosts), *sock)
	if err := api.Serve(ctx, api.Protect(s.Handler()), ls...); err != nil {
		log.Print(err)
	}
}

// parseHosts reads -hosts: name=https://ip:port, comma-separated.
func parseHosts(spec string) ([]sched.Host, error) {
	if spec == "" {
		return nil, errors.New("-hosts: want name=https://ip:port,...")
	}
	var out []sched.Host
	for _, kv := range strings.Split(spec, ",") {
		name, raw, ok := strings.Cut(kv, "=")
		u, err := url.Parse(raw)
		if !ok || err != nil || u.Scheme != "https" || u.Host == "" || u.Path != "" {
			return nil, fmt.Errorf("-hosts %q: want name=https://ip:port", kv)
		}
		out = append(out, sched.Host{Name: name, URL: "https://" + u.Host})
	}
	return out, nil
}

// mtlsClient presents the client certificate and trusts only ca for the
// hosts' server certificates.
func mtlsClient(certFile, keyFile, caFile string) (*http.Client, error) {
	if certFile == "" || keyFile == "" || caFile == "" {
		return nil, errors.New("want -tls-cert, -tls-key and -tls-ca")
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, err
	}
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, errors.New("-tls-ca: no certificate in " + caFile)
	}
	return &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
		MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}, RootCAs: roots}}}, nil
}
