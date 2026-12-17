package main

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"faqbot/backend/internal/config"
	"faqbot/backend/internal/handlers"
	"faqbot/backend/internal/repository"
)

func loadWorkerTLS(dir, identity string) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(filepath.Join(dir, "server.crt"), filepath.Join(dir, "server.key"))
	if err != nil {
		return nil, errors.New("cannot load AI worker interface server credentials")
	}
	ca, err := os.ReadFile(filepath.Join(dir, "client-ca.crt"))
	if err != nil {
		return nil, errors.New("cannot load AI worker interface client CA")
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, errors.New("invalid AI worker interface client CA")
	}
	return &tls.Config{
		MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert},
		ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: roots,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.VerifiedChains) == 0 {
				return errors.New("unverified AI worker certificate")
			}
			for _, name := range state.VerifiedChains[0][0].DNSNames {
				if strings.EqualFold(name, identity) {
					return nil
				}
			}
			return errors.New("unexpected AI worker certificate identity")
		},
	}, nil
}

func startWorkerServer(cfg config.Config, docs *repository.DocumentUploads) (*http.Server, <-chan error, error) {
	tlsConfig, err := loadWorkerTLS(cfg.AIWorkerTLSDir, cfg.AIWorkerDNSName)
	if err != nil {
		return nil, nil, err
	}
	listener, err := net.Listen("tcp", cfg.AIWorkerListenAddr)
	if err != nil {
		return nil, nil, err
	}
	server := &http.Server{
		Addr:    listener.Addr().String(),
		Handler: handlers.NewWorkerDocuments(docs), TLSConfig: tlsConfig,
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second,
		WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10,
	}
	done := make(chan error, 1)
	go func() { done <- server.ServeTLS(listener, "", "") }()
	return server, done, nil
}
