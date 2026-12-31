package resultconsumer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"time"
	"unicode/utf8"

	"faqbot/backend/internal/jsonobject"
	"faqbot/backend/internal/messaging"
	"faqbot/backend/internal/repository"

	amqp "github.com/rabbitmq/amqp091-go"
)

func deadDocumentResult(d amqp.Delivery) (messaging.Message, error) {
	if len(d.Body) > 16<<10 || !utf8.Valid(d.Body) {
		return messaging.Message{}, messaging.ErrInvalidResult
	}
	fields := jsonobject.Decode(json.NewDecoder(bytes.NewReader(d.Body)))
	if fields == nil || fields["status"] != nil || fields["error_code"] != nil {
		return messaging.Message{}, messaging.ErrInvalidResult
	}
	var event string
	if json.Unmarshal(fields["event_type"], &event) != nil ||
		event != "document.index" && event != "document.reindex" || d.Type != "" && d.Type != event {
		return messaging.Message{}, messaging.ErrInvalidResult
	}
	fields["event_type"] = json.RawMessage(`"` + event + `.failed"`)
	fields["status"] = json.RawMessage(`"failed"`)
	fields["error_code"] = json.RawMessage(`"processing_failed"`)
	result, err := json.Marshal(fields)
	if err != nil {
		return messaging.Message{}, err
	}
	return messaging.DecodeResult(result, event+".failed", "jobs.failed")
}

func (c *Consumer) recoverDocument(ctx context.Context, ch *amqp.Channel, returns <-chan amqp.Return, confirms <-chan amqp.Confirmation, d amqp.Delivery) error {
	msg, err := deadDocumentResult(d)
	if err == nil {
		applyCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
		err = c.apply.Apply(applyCtx, msg)
		cancel()
		if err != nil && !errors.Is(err, repository.ErrStale) &&
			!errors.Is(err, repository.ErrScope) && !errors.Is(err, repository.ErrConflict) {
			return err
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil && !errors.Is(err, repository.ErrStale) && !errors.Is(err, repository.ErrConflict) {
		if err := publishDead(ctx, ch, returns, confirms, d); err != nil {
			return err
		}
	}
	return d.Ack(false)
}
