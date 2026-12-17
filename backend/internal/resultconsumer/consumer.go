package resultconsumer

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"time"

	"faqbot/backend/internal/messaging"
	"faqbot/backend/internal/repository"

	amqp "github.com/rabbitmq/amqp091-go"
)

const queue = "faq.go-job-results"
const deadQueue = "faq.go-job-results.dlq"

type applier interface {
	Apply(context.Context, messaging.Message) error
}

type Consumer struct {
	url          string
	exchangeType string
	documentDLQ  string
	apply        applier
	log          *slog.Logger
}

func New(url, exchangeType, documentDLQ string, apply applier, log *slog.Logger) *Consumer {
	return &Consumer{url: url, exchangeType: exchangeType, documentDLQ: documentDLQ, apply: apply, log: log}
}

func (c *Consumer) Run(ctx context.Context) {
	delay := time.Second
	for ctx.Err() == nil {
		err := c.consume(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			c.log.Warn("result consumer disconnected")
		}
		if !pause(ctx, delay) {
			return
		}
		if delay < 30*time.Second {
			delay *= 2
			if delay > 30*time.Second {
				delay = 30 * time.Second
			}
		}
	}
}

func (c *Consumer) consume(ctx context.Context) error {
	var stop func() bool
	conn, err := amqp.DialConfig(c.url, amqp.Config{Dial: func(network, addr string) (net.Conn, error) {
		socket, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		stop = context.AfterFunc(ctx, func() { _ = socket.Close() })
		return socket, nil
	}})
	if stop != nil {
		defer stop()
	}
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	if err != nil {
		return err
	}
	defer func() { _ = ch.Close() }()
	if err := ch.ExchangeDeclare("faq.job-results", c.exchangeType, true, false, false, false, nil); err != nil {
		return err
	}
	if _, err := ch.QueueDeclare(deadQueue, true, false, false, false, nil); err != nil {
		return err
	}
	if _, err := ch.QueueDeclare(queue, true, false, false, false, nil); err != nil {
		return err
	}
	for _, key := range []string{"jobs.completed", "jobs.failed"} {
		if err := ch.QueueBind(queue, key, "faq.job-results", false, nil); err != nil {
			return err
		}
	}
	if err := ch.Qos(1, 0, false); err != nil {
		return err
	}
	returns := ch.NotifyReturn(make(chan amqp.Return, 1))
	confirms := ch.NotifyPublish(make(chan amqp.Confirmation, 1))
	if err := ch.Confirm(false); err != nil {
		return err
	}
	deliveries, err := ch.Consume(queue, "", false, false, false, false, nil)
	if err != nil {
		return err
	}
	var rejectedJobs <-chan amqp.Delivery
	if c.documentDLQ != "" {
		rejectedJobs, err = ch.Consume(c.documentDLQ, "", false, false, false, false, nil)
		if err != nil {
			return err
		}
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case d, ok := <-deliveries:
			if !ok {
				return errors.New("result delivery closed")
			}
			if err := c.handle(ctx, ch, returns, confirms, d); err != nil {
				return err
			}
		case d, ok := <-rejectedJobs:
			if !ok {
				return errors.New("document dead letter delivery closed")
			}
			if err := c.recoverDocument(ctx, ch, returns, confirms, d); err != nil {
				return err
			}
		}
	}
}

func (c *Consumer) handle(ctx context.Context, ch *amqp.Channel, returns <-chan amqp.Return, confirms <-chan amqp.Confirmation, d amqp.Delivery) error {
	msg, err := messaging.DecodeResult(d.Body, d.Type, d.RoutingKey)
	if d.Exchange != "faq.job-results" {
		err = messaging.ErrInvalidResult
	}
	if err == nil {
		for attempt := 0; attempt < 3; attempt++ {
			applyCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
			err = c.apply.Apply(applyCtx, msg)
			cancel()
			if err == nil || errors.Is(err, repository.ErrStale) {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return d.Ack(false)
			}
			if errors.Is(err, repository.ErrScope) || errors.Is(err, repository.ErrConflict) {
				break
			}
			if attempt < 2 && !pause(ctx, time.Duration(attempt+1)*time.Second) {
				return ctx.Err()
			}
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := publishDead(ctx, ch, returns, confirms, d); err != nil {
		return err
	}
	return d.Ack(false)
}

func publishDead(ctx context.Context, ch *amqp.Channel, returns <-chan amqp.Return, confirms <-chan amqp.Confirmation, d amqp.Delivery) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := ch.PublishWithContext(ctx, "", deadQueue, true, false, amqp.Publishing{
		ContentType: "application/json", DeliveryMode: amqp.Persistent, Body: d.Body,
		Type: d.Type, MessageId: d.MessageId, CorrelationId: d.CorrelationId,
	}); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case _, ok := <-returns:
		if !ok {
			return errors.New("result return channel closed")
		}
		return errors.New("result dead letter returned")
	case confirm, ok := <-confirms:
		if !ok || !confirm.Ack {
			return errors.New("result dead letter not confirmed")
		}
		select {
		case <-returns:
			return errors.New("result dead letter returned")
		default:
			return nil
		}
	}
}

func pause(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
