package amqppub

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"regexp"
	"sync"
	"time"
	"unicode/utf8"

	"faqbot/backend/internal/messaging"

	amqp "github.com/rabbitmq/amqp091-go"
)

var (
	ErrInvalid     = errors.New("invalid publication")
	ErrUnavailable = errors.New("publisher unavailable")
	ErrNack        = errors.New("publication rejected")
	ErrReturned    = errors.New("publication unroutable")
	ErrUnknown     = errors.New("publication outcome unknown")
	ErrClosed      = errors.New("publisher closed")
)

type failure struct {
	kind  error
	cause error
}

func (e *failure) Error() string { return e.kind.Error() }
func (e *failure) Unwrap() []error {
	if e.cause == nil {
		return []error{e.kind}
	}
	return []error{e.kind, e.cause}
}

type Options struct {
	URL     string
	Timeout time.Duration
}

type Publisher struct {
	options   Options
	gate      chan struct{}
	life      context.Context
	cancel    context.CancelFunc
	conn      *amqp.Connection
	ch        *amqp.Channel
	socket    net.Conn
	confirms  <-chan amqp.Confirmation
	returns   <-chan amqp.Return
	closeOnce sync.Once
}

func New(options Options) (*Publisher, error) {
	if options.URL == "" || options.Timeout <= 0 || options.Timeout > time.Minute {
		return nil, ErrInvalid
	}
	life, cancel := context.WithCancel(context.Background())
	p := &Publisher{options: options, gate: make(chan struct{}, 1), life: life, cancel: cancel}
	p.gate <- struct{}{}
	return p, nil
}

func (p *Publisher) Publish(ctx context.Context, message messaging.Message) error {
	exchange, key := messaging.Route(message.EventType)
	if exchange != "faq.jobs" || !validMessage(message) {
		return ErrInvalid
	}
	body, err := json.Marshal(message)
	if err != nil {
		return &failure{ErrInvalid, err}
	}
	ctx, cancel := context.WithTimeout(ctx, p.options.Timeout)
	defer cancel()
	stopLife := context.AfterFunc(p.life, cancel)
	defer stopLife()
	select {
	case <-ctx.Done():
		return p.beforeError(ctx, ctx.Err())
	case <-p.gate:
	}
	defer func() { p.gate <- struct{}{} }()
	if ctx.Err() != nil || p.life.Err() != nil {
		return p.beforeError(ctx, ctx.Err())
	}
	if p.ch != nil && (p.ch.IsClosed() || p.conn.IsClosed()) {
		p.drop()
	}
	for attempt := 0; p.ch == nil && attempt < 3; attempt++ {
		err = p.connect(ctx)
		if err == nil {
			break
		}
		p.drop()
		if attempt < 2 {
			timer := time.NewTimer(time.Duration(1<<attempt) * 100 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return p.beforeError(ctx, err)
			case <-timer.C:
			}
		}
	}
	if p.ch == nil || err != nil {
		return p.beforeError(ctx, err)
	}
	if ctx.Err() != nil {
		p.drop()
		return p.beforeError(ctx, ctx.Err())
	}
	stop := interrupt(ctx, p.socket)
	err = p.ch.Publish(exchange, key, true, false, amqp.Publishing{
		ContentType: "application/json", DeliveryMode: amqp.Persistent,
		Type: message.EventType, MessageId: message.JobID, CorrelationId: message.OperationID,
		Body: body,
	})
	if err == nil {
		err = p.confirm(ctx)
	} else {
		err = &failure{ErrUnknown, errors.Join(err, ctx.Err())}
	}
	stopped := stop()
	if !stopped && err == nil {
		err = &failure{ErrUnknown, ctx.Err()}
	}
	if !stopped || err != nil && !errors.Is(err, ErrNack) && !errors.Is(err, ErrReturned) {
		p.drop()
	}
	return err
}

func (p *Publisher) beforeError(ctx context.Context, err error) error {
	if p.life.Err() != nil {
		return ErrClosed
	}
	if ctx.Err() != nil {
		return &failure{ErrUnavailable, ctx.Err()}
	}
	return &failure{ErrUnavailable, err}
}

func interrupt(ctx context.Context, conn net.Conn) func() bool {
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = conn.Close()
		close(done)
	})
	return func() bool {
		if stop() {
			return true
		}
		<-done
		return false
	}
}

func (p *Publisher) connect(ctx context.Context) error {
	var stop func() bool
	conn, err := amqp.DialConfig(p.options.URL, amqp.Config{Dial: func(network, addr string) (net.Conn, error) {
		socket, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		p.socket = socket
		stop = interrupt(ctx, socket)
		return socket, nil
	}})
	if stop != nil {
		defer stop()
	}
	if err != nil {
		return err
	}
	p.conn = conn
	ch, err := conn.Channel()
	if err != nil {
		return err
	}
	p.ch = ch
	p.returns = ch.NotifyReturn(make(chan amqp.Return, 1))
	p.confirms = ch.NotifyPublish(make(chan amqp.Confirmation, 1))
	return ch.Confirm(false)
}

func (p *Publisher) confirm(ctx context.Context) error {
	returned := false
	for {
		select {
		case <-ctx.Done():
			return &failure{ErrUnknown, ctx.Err()}
		case _, ok := <-p.returns:
			if !ok {
				return &failure{ErrUnknown, ErrUnavailable}
			}
			returned = true
		case c, ok := <-p.confirms:
			if !ok {
				return &failure{ErrUnknown, ErrUnavailable}
			}
			select {
			case _, ok := <-p.returns:
				returned = returned || ok
			default:
			}
			if returned {
				return ErrReturned
			}
			if !c.Ack {
				return ErrNack
			}
			return nil
		}
	}
}

var uuid = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func validMessage(m messaging.Message) bool {
	if m.SchemaVersion != 1 || !uuid.MatchString(m.JobID) || !uuid.MatchString(m.OperationID) ||
		!uuid.MatchString(m.AccountID) || !uuid.MatchString(m.AgentID) ||
		m.Attempt < 1 || m.Attempt > 100 || m.KnowledgeRevision < 1 ||
		!utf8.ValidString(m.RequestID) || !utf8.ValidString(m.TraceID) ||
		utf8.RuneCountInString(m.RequestID) < 1 || utf8.RuneCountInString(m.RequestID) > 128 ||
		utf8.RuneCountInString(m.TraceID) < 1 || utf8.RuneCountInString(m.TraceID) > 128 ||
		m.Status != "" || len(m.ErrorCode) != 0 || m.ChunksIndexed != nil || len(m.Results) != 0 {
		return false
	}
	if m.EventType == "coverage.run" {
		return uuid.MatchString(m.CoverageRunID) && m.DocumentID == "" && m.DocumentVersion == 0
	}
	return uuid.MatchString(m.DocumentID) && m.DocumentVersion > 0 && m.CoverageRunID == ""
}

func (p *Publisher) drop() {
	if p.socket != nil {
		_ = p.socket.Close()
	}
	p.socket = nil
	p.conn = nil
	p.ch = nil
	p.confirms = nil
	p.returns = nil
}

func (p *Publisher) Close() {
	p.closeOnce.Do(func() {
		p.cancel()
		<-p.gate
		p.drop()
		p.gate <- struct{}{}
	})
}
