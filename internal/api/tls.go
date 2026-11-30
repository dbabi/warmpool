package api

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
)

// CheckPrivate accepts only a private IP literal and port for the mutual
// TLS listener (#8): never 0.0.0.0, ::, a loopback address or a name. A
// loopback address would put the root-equivalent API behind TLS for no one
// but local processes, which the Unix socket already serves.
func CheckPrivate(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	switch {
	case ip == nil:
		return fmt.Errorf("api: -listen-tls %s: want an IP literal, not a name", addr)
	case ip.IsUnspecified(), ip.IsLoopback():
		return fmt.Errorf("api: -listen-tls %s: want a private address, not %s", addr, host)
	case !ip.IsPrivate():
		return fmt.Errorf("api: refusing a mutual TLS listener on non-private address %s", addr)
	}
	return nil
}

// ListenMTLS listens on a private addr with TLS 1.3, presenting the cert in
// certFile and keyFile and accepting only clients whose certificate the CA
// in clientCAFile signed. A client with no certificate, or another CA's,
// never reaches the HTTP handler.
func ListenMTLS(addr, certFile, keyFile, clientCAFile string) (net.Listener, error) {
	if err := CheckPrivate(addr); err != nil {
		return nil, err
	}
	cfg, err := mtlsConfig(certFile, keyFile, clientCAFile)
	if err != nil {
		return nil, err
	}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	return tls.NewListener(l, cfg), nil
}

func mtlsConfig(certFile, keyFile, clientCAFile string) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("api: TLS key pair: %w", err)
	}
	pem, err := os.ReadFile(clientCAFile)
	if err != nil {
		return nil, fmt.Errorf("api: client CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, errors.New("api: client CA: no certificate in " + clientCAFile)
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pool,
	}, nil
}
