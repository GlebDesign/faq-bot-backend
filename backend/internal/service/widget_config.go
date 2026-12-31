package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/models"
)

var ErrInvalidWidgetConfig = errors.New("invalid widget config")

type WidgetConfigStore interface {
	Read(context.Context, string, string) (models.WidgetSettings, error)
	Apply(context.Context, *sql.Tx, string, string, int64, models.WidgetConfig) (models.WidgetSettings, error)
}

type WidgetConfigOperations interface {
	Reserve(context.Context, *sql.Tx, models.AgentOperation) (models.AgentOperation, error)
	Complete(context.Context, *sql.Tx, models.AgentOperation) error
}

type WidgetConfigs struct {
	pool       *sql.DB
	store      WidgetConfigStore
	operations WidgetConfigOperations
	audit      AuditWriter
}

func NewWidgetConfigs(pool *sql.DB, store WidgetConfigStore, operations WidgetConfigOperations, audit AuditWriter) *WidgetConfigs {
	return &WidgetConfigs{pool: pool, store: store, operations: operations, audit: audit}
}

func DefaultWidgetConfig() models.WidgetConfig {
	return models.WidgetConfig{
		SchemaVersion: 1, Name: "Помощник", Greeting: "Чем помочь?",
		PrimaryColor: "#2563EB", BackgroundColor: "#FFFFFF", MessageColor: "#EFF6FF", TextColor: "#111827",
		FontFamily: "system", FontSize: 16, Radius: 16, ButtonShape: "circle",
		Position: "bottom_right", OffsetX: 24, OffsetY: 24, IconID: "chat",
		Placeholder: "Введите вопрос", ButtonLabel: "Открыть чат",
	}
}

var (
	widgetAssetID = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9_-]{0,79}$")
	widgetColor   = regexp.MustCompile("^#[A-Fa-f0-9]{6}$")
)

func validWidgetConfig(c models.WidgetConfig) bool {
	return c.SchemaVersion == 1 &&
		validRequiredText(c.Name, 100) &&
		(c.AvatarAssetID == nil || widgetAssetID.MatchString(*c.AvatarAssetID)) &&
		validRequiredText(c.Greeting, 500) &&
		widgetColor.MatchString(c.PrimaryColor) && widgetColor.MatchString(c.BackgroundColor) &&
		widgetColor.MatchString(c.MessageColor) && widgetColor.MatchString(c.TextColor) &&
		oneOf(c.FontFamily, "system", "Arial", "Verdana") &&
		c.FontSize >= 12 && c.FontSize <= 24 && c.Radius >= 0 && c.Radius <= 32 &&
		oneOf(c.ButtonShape, "circle", "rounded", "square") &&
		oneOf(c.Position, "bottom_left", "bottom_right") &&
		c.OffsetX >= 0 && c.OffsetX <= 64 && c.OffsetY >= 0 && c.OffsetY <= 64 &&
		oneOf(c.IconID, "chat", "help", "message") &&
		validRequiredText(c.Placeholder, 100) && validRequiredText(c.ButtonLabel, 40)
}

func (w *WidgetConfigs) Get(ctx context.Context, scope Scope, agentID string) (models.WidgetSettings, error) {
	if err := scope.authorizeOwnerOrAdmin(); err != nil {
		return models.WidgetSettings{}, err
	}
	if !auditUUID.MatchString(agentID) {
		return models.WidgetSettings{}, ErrAgentNotFound
	}
	return w.store.Read(ctx, scope.accountID, agentID)
}

func (w *WidgetConfigs) Mutate(ctx context.Context, scope Scope, agentID, operation, key string, revision int64, config models.WidgetConfig) (models.WidgetSettings, error) {
	if err := scope.authorizeOwnerOrAdmin(); err != nil {
		return models.WidgetSettings{}, err
	}
	if !auditUUID.MatchString(agentID) {
		return models.WidgetSettings{}, ErrAgentNotFound
	}
	if !validIdempotencyKey(key) || revision < 1 || (operation == "patch" && !validWidgetConfig(config)) || (operation != "patch" && operation != "reset") {
		return models.WidgetSettings{}, ErrInvalidWidgetConfig
	}
	if operation == "reset" {
		config = DefaultWidgetConfig()
	}
	keyHash := sha256.Sum256([]byte(key))
	payloadHash, err := json.Marshal(struct {
		Operation string
		Revision  int64
		Config    models.WidgetConfig
	}{operation, revision, config})
	if err != nil {
		return models.WidgetSettings{}, fmt.Errorf("encode widget config operation: %w", err)
	}
	requestHash := sha256.Sum256(payloadHash)
	candidate := models.AgentOperation{ID: newUUID(), AccountID: scope.accountID, ActorID: scope.actorID, Operation: "widget_settings", Resource: agentID, KeyHash: keyHash[:], PayloadHash: requestHash[:]}
	var result models.WidgetSettings
	err = db.WithReadCommitted(ctx, w.pool, func(ctx context.Context, tx *sql.Tx) error {
		op, err := w.operations.Reserve(ctx, tx, candidate)
		if err != nil {
			return err
		}
		if len(op.Result) > 0 {
			if err := json.Unmarshal(op.Result, &result); err != nil {
				return fmt.Errorf("decode widget config replay: %w", err)
			}
			return nil
		}
		result, err = w.store.Apply(ctx, tx, scope.accountID, agentID, revision, config)
		if err != nil {
			return err
		}
		actor := models.AuditActor{Type: "user", ID: scope.actorID}
		event := models.AuditEvent{
			OperationID: op.ID, Scope: "tenant", AccountID: scope.accountID, Action: "widget.settings_updated",
			EntityType: "widget", EntityID: agentID, Outcome: "success", OccurredAt: time.Now().UTC(),
			RequestID: op.ID, SourceService: "go-api",
			Metadata: map[string]any{"field_names_changed": []string{"widget_settings"}, "request_id_source": "server_operation"},
		}
		if err := w.audit.WriteInTx(ctx, tx, actor, event); err != nil {
			return err
		}
		op.Result, err = json.Marshal(result)
		if err != nil {
			return fmt.Errorf("encode widget config replay: %w", err)
		}
		return w.operations.Complete(ctx, tx, op)
	})
	return result, err
}
