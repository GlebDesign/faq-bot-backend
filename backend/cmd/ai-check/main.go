package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"faqbot/backend/internal/aiclient"
	"faqbot/backend/internal/aipb"

	"google.golang.org/grpc/codes"
)

func main() {
	dir := flag.String("tls-dir", "", "directory with server-ca.crt, client.crt and client.key")
	address := flag.String("address", "127.0.0.1:50051", "AI gRPC address")
	name := flag.String("server-name", "faq-ai", "expected server DNS identity")
	timeout := flag.Duration("timeout", 3*time.Second, "maximum RPC duration")
	parentTimeout := flag.Duration("parent-timeout", 0, "deadline of the caller context")
	cancelAfter := flag.Duration("cancel-after", 0, "cancel the caller context after this interval")
	requestID := flag.String("request-id", "probe-success", "synthetic request identifier")
	expect := flag.String("expect", codes.OK.String(), "expected gRPC code")
	flag.Parse()

	if err := run(*dir, *address, *name, *requestID, *expect, *timeout, *parentTimeout, *cancelAfter); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println("transport probe:", *expect)
}

func run(dir, address, name, requestID, expect string, timeout, parentTimeout, cancelAfter time.Duration) (err error) {
	cert, err := tls.LoadX509KeyPair(filepath.Join(dir, "client.crt"), filepath.Join(dir, "client.key"))
	if err != nil {
		return errors.New("cannot load client credentials")
	}
	ca, err := os.ReadFile(filepath.Join(dir, "server-ca.crt"))
	if err != nil {
		return errors.New("cannot load server CA")
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return errors.New("invalid server CA")
	}
	c, err := aiclient.New(address, &tls.Config{ServerName: name, RootCAs: roots, Certificates: []tls.Certificate{cert}}, timeout)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, c.Close()) }()
	req := &aipb.GenerateAnswerRequest{
		RequestId: requestID, Question: "Synthetic question",
		AccountId: "00000000-0000-4000-8000-000000000001",
		AgentId:   "00000000-0000-4000-8000-000000000003",
	}
	parent := context.Background()
	if parentTimeout > 0 {
		var stop context.CancelFunc
		parent, stop = context.WithTimeout(parent, parentTimeout)
		defer stop()
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	if requestID == "probe-invalid" {
		req.AccountId = ""
	}
	if cancelAfter > 0 {
		timer := time.AfterFunc(cancelAfter, cancel)
		defer timer.Stop()
	}
	res, callErr := c.Generate(ctx, req)
	code := codes.OK
	if callErr != nil {
		var rpcErr *aiclient.CallError
		if !errors.As(callErr, &rpcErr) {
			return callErr
		}
		code = rpcErr.Code
	}
	if code.String() != expect {
		return fmt.Errorf("got %s, expected %s", code, expect)
	}
	if code == codes.OK && (res.GetHasAnswer() || res.GetReason() != "no_answer" || res.GetUsage() == nil || res.GetUsage().GetAvailable()) {
		return errors.New("unexpected stub response")
	}
	return nil
}
