package aiclient

import (
	"context"
	"crypto/tls"
	"errors"
	"time"

	"faqbot/backend/internal/aipb"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
)

const MaxRequestBytes = 64000

type Client struct {
	conn    *grpc.ClientConn
	stub    aipb.AIServiceClient
	timeout time.Duration
}

type CallError struct {
	Code  codes.Code
	cause error
}

func (e *CallError) Error() string { return "AI RPC: " + e.Code.String() }
func (e *CallError) Unwrap() error { return e.cause }

func New(address string, config *tls.Config, timeout time.Duration) (*Client, error) {
	if address == "" || config == nil || config.ServerName == "" || config.RootCAs == nil ||
		len(config.Certificates) == 0 || config.InsecureSkipVerify || timeout <= 0 {
		return nil, errors.New("invalid AI client configuration")
	}
	cfg := config.Clone()
	if cfg.MinVersion < tls.VersionTLS12 {
		cfg.MinVersion = tls.VersionTLS12
	}
	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(credentials.NewTLS(cfg)),
		grpc.WithDisableRetry(), grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(128000), grpc.MaxCallSendMsgSize(MaxRequestBytes)))
	if err != nil {
		return nil, &CallError{Code: codes.Internal, cause: err}
	}
	return &Client{conn: conn, stub: aipb.NewAIServiceClient(conn), timeout: timeout}, nil
}

func (c *Client) Close() error { return c.conn.Close() }

func (c *Client) Generate(ctx context.Context, req *aipb.GenerateAnswerRequest) (*aipb.GenerateAnswerResponse, error) {
	if req.GetRequestId() == "" {
		return nil, &CallError{Code: codes.InvalidArgument}
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	res, err := c.stub.GenerateAnswer(ctx, req)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, &CallError{Code: status.FromContextError(ctxErr).Code(), cause: errors.Join(err, ctxErr)}
	}
	if err != nil {
		code := status.Code(err)
		switch code {
		case codes.DeadlineExceeded:
			err = errors.Join(err, context.DeadlineExceeded)
		case codes.Canceled:
			err = errors.Join(err, context.Canceled)
		}
		return nil, &CallError{Code: code, cause: err}
	}
	if res.GetRequestId() != req.GetRequestId() {
		return nil, &CallError{Code: codes.DataLoss}
	}
	return res, nil
}
