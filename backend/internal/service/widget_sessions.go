package service

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/models"
)

var (
	ErrInvalidWidgetSession = errors.New("invalid widget session request")
	widgetPublicID          = regexp.MustCompile(`^[A-Za-z0-9_-]{1,80}$`)
)

const widgetConsentVersion = "v1"

type WidgetSessionStore interface {
	IssueTicket(context.Context, *sql.Tx, models.PublishedWidget, string, [32]byte) error
	ConsumeTicket(context.Context, *sql.Tx, models.PublishedWidget, string, [32]byte) error
	Published(context.Context, *sql.Tx, string, string) (models.PublishedWidget, error)
	Insert(context.Context, *sql.Tx, models.VerifiedWidgetSession, string, int64, [32]byte) (time.Time, error)
	Verify(context.Context, [32]byte) (models.VerifiedWidgetSession, error)
	AllowsOrigin(context.Context, string) (bool, error)
}

type WidgetSessions struct {
	pool  *sql.DB
	store WidgetSessionStore
}

func NewWidgetSessions(pool *sql.DB, store WidgetSessionStore) *WidgetSessions {
	return &WidgetSessions{pool: pool, store: store}
}

func validWidgetOrigin(origin string) bool {
	if len(origin) > 255 {
		return false
	}
	u, err := url.Parse(origin)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Hostname() != "" &&
		!strings.ContainsAny(u.Host, "%,") && origin == u.Scheme+"://"+u.Host
}

func (s *WidgetSessions) AllowsOrigin(ctx context.Context, origin string) (bool, error) {
	if !validWidgetOrigin(origin) {
		return false, nil
	}
	return s.store.AllowsOrigin(ctx, origin)
}

func (s *WidgetSessions) Create(ctx context.Context, publicID, origin string) (models.WidgetSession, error) {
	return s.create(ctx, publicID, origin, "", "")
}

func (s *WidgetSessions) Ticket(ctx context.Context, publicID, origin string) (string, error) {
	if !validWidgetOrigin(origin) || !widgetPublicID.MatchString(publicID) {
		return "", ErrForbidden
	}
	token := rand.Text()
	err := db.WithTx(ctx, s.pool, func(ctx context.Context, tx *sql.Tx) error {
		p, err := s.store.Published(ctx, tx, publicID, origin)
		if err != nil {
			return err
		}
		if !p.OriginAllowed || strings.TrimSpace(p.CompanyName) == "" {
			return ErrForbidden
		}
		return s.store.IssueTicket(ctx, tx, p, origin, sha256.Sum256([]byte(token)))
	})
	if err != nil {
		return "", err
	}
	return token, nil
}

func (s *WidgetSessions) Exchange(ctx context.Context, publicID, parent, frame, ticket string) (models.WidgetSession, error) {
	if !validWidgetOrigin(frame) || ticket == "" {
		return models.WidgetSession{}, ErrForbidden
	}
	return s.create(ctx, publicID, parent, frame, ticket)
}

func (s *WidgetSessions) create(ctx context.Context, publicID, origin, frame, ticket string) (models.WidgetSession, error) {
	if !validWidgetOrigin(origin) {
		return models.WidgetSession{}, ErrForbidden
	}
	if !widgetPublicID.MatchString(publicID) {
		return models.WidgetSession{}, ErrInvalidWidgetSession
	}
	var out models.WidgetSession
	err := db.WithTx(ctx, s.pool, func(ctx context.Context, tx *sql.Tx) error {
		published, err := s.store.Published(ctx, tx, publicID, origin)
		if err != nil {
			return err
		}
		if !published.OriginAllowed {
			return ErrForbidden
		}
		if strings.TrimSpace(published.CompanyName) == "" {
			return ErrAgentNotFound
		}
		if frame != "" {
			if err := s.store.ConsumeTicket(ctx, tx, published, origin, sha256.Sum256([]byte(ticket))); err != nil {
				return err
			}
		}
		config, err := decodePublishedWidget(published.Config)
		if err != nil {
			return err
		}
		var secret [32]byte
		if _, err := rand.Read(secret[:]); err != nil {
			return fmt.Errorf("generate widget token: %w", err)
		}
		token := base64.RawURLEncoding.EncodeToString(secret[:])
		session := models.VerifiedWidgetSession{
			Origin: frame, AccountID: published.AccountID, AgentID: published.AgentID, VisitorID: newUUID(),
			ConversationID: newUUID(), ConsentVersion: widgetConsentVersion,
		}
		expiresAt, err := s.store.Insert(ctx, tx, session, origin, published.ConfigRevision, sha256.Sum256([]byte(token)))
		if err != nil {
			return err
		}
		out = models.WidgetSession{
			Token: token, ExpiresAt: expiresAt, ConversationID: session.ConversationID,
			ConfigRevision: published.ConfigRevision, Config: config,
			ConsentVersion: session.ConsentVersion,
			ConsentText:    fmt.Sprintf("Я согласен(на) передать мой email компании „%s“, чтобы она могла связаться со мной по этому вопросу", published.CompanyName),
		}
		return nil
	})
	if err != nil {
		return models.WidgetSession{}, err
	}
	return out, nil
}

func decodePublishedWidget(raw []byte) (models.WidgetConfig, error) {
	var config models.WidgetConfig
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || len(fields) != 18 {
		return config, ErrInvalidWidgetConfig
	}
	for name, value := range fields {
		if name != "avatar_asset_id" && bytes.Equal(value, []byte("null")) {
			return config, ErrInvalidWidgetConfig
		}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&config); err != nil || !validWidgetConfig(config) {
		return config, ErrInvalidWidgetConfig
	}
	for _, key := range [...]string{"schema_version", "name", "avatar_asset_id", "greeting", "primary_color", "background_color", "message_color", "text_color", "font_family", "font_size", "radius", "button_shape", "position", "offset_x", "offset_y", "icon_id", "placeholder", "button_label"} {
		if _, ok := fields[key]; !ok {
			return config, ErrInvalidWidgetConfig
		}
	}
	return config, nil
}

func (s *WidgetSessions) VerifyWidgetSession(ctx context.Context, token string) (models.VerifiedWidgetSession, error) {
	const tokenSize = 32
	if len(token) != base64.RawURLEncoding.EncodedLen(tokenSize) {
		return models.VerifiedWidgetSession{}, ErrUnauthorized
	}
	if _, err := base64.RawURLEncoding.Strict().DecodeString(token); err != nil {
		return models.VerifiedWidgetSession{}, ErrUnauthorized
	}
	hash := sha256.Sum256([]byte(token))
	session, err := s.store.Verify(ctx, hash)
	if err != nil {
		return models.VerifiedWidgetSession{}, err
	}
	session.TokenHash = hash
	return session, nil
}
