package service

import (
	"context"
	"database/sql"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/models"
)

type InstallationStore interface {
	Company(context.Context, *sql.Tx, string, *string) (string, bool, error)
	Origins(context.Context, *sql.Tx, string, string, string, bool) ([]string, bool, error)
}

type Installation struct {
	Pool  *sql.DB
	Store InstallationStore
	Audit AuditWriter
}

func (s Installation) Company(ctx context.Context, scope Scope, name *string) (string, error) {
	if err := scope.authorizeOwnerOrAdmin(); err != nil {
		return "", err
	}
	if name != nil && (!validRequiredText(*name, 200) || strings.TrimSpace(*name) != *name || strings.IndexFunc(*name, unicode.IsControl) >= 0) {
		return "", ErrInvalidAgent
	}
	var result string
	err := db.WithTx(ctx, s.Pool, func(ctx context.Context, tx *sql.Tx) error {
		value, changed, err := s.Store.Company(ctx, tx, scope.accountID, name)
		if err != nil {
			return err
		}
		result = value
		if !changed {
			return nil
		}
		return s.record(ctx, tx, scope, "account.company_updated", "account", scope.accountID)
	})
	return result, err
}

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
var numericLabel = regexp.MustCompile(`^([0-9]+|0x[0-9a-f]*)$`)

func installOrigin(origin string) bool {
	if !validWidgetOrigin(origin) {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || strings.HasSuffix(u.Host, ":") {
		return false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || port[0] == '0' || n == 0 || u.Scheme == "http" && n == 80 || u.Scheme == "https" && n == 443 {
			return false
		}
	}
	host := u.Hostname()
	ip, err := netip.ParseAddr(host)
	if u.Scheme == "http" && host != "localhost" && !ip.IsLoopback() {
		return false
	}
	if err == nil {
		return !ip.Is4In6() && ip.String() == host && ip.Is6() == strings.HasPrefix(u.Host, "[")
	}
	if len(host) > 253 || strings.Contains(u.Host, "[") {
		return false
	}
	labels := strings.Split(host, ".")
	for _, label := range labels {
		if !dnsLabel.MatchString(label) {
			return false
		}
	}
	return !numericLabel.MatchString(labels[len(labels)-1])
}

func (s Installation) Origins(ctx context.Context, scope Scope, agent string, origin *string, remove bool) ([]string, error) {
	if err := scope.authorizeOwnerOrAdmin(); err != nil {
		return nil, err
	}
	if !auditUUID.MatchString(agent) {
		return nil, ErrAgentNotFound
	}
	value := ""
	if origin != nil {
		value = *origin
		if !validRequiredText(value, 255) || !remove && !installOrigin(value) {
			return nil, ErrInvalidAgent
		}
	}
	var result []string
	err := db.WithTx(ctx, s.Pool, func(ctx context.Context, tx *sql.Tx) error {
		items, changed, err := s.Store.Origins(ctx, tx, scope.accountID, agent, value, remove)
		if err != nil {
			return err
		}
		result = items
		if !changed {
			return nil
		}
		action := "widget.integration_enabled"
		if remove {
			action = "widget.integration_disabled"
		}
		return s.record(ctx, tx, scope, action, "widget", agent)
	})
	return result, err
}

func (s Installation) record(ctx context.Context, tx *sql.Tx, scope Scope, action, entity, id string) error {
	return s.Audit.WriteInTx(ctx, tx, models.AuditActor{Type: "user", ID: scope.actorID}, models.AuditEvent{
		OperationID: newUUID(), Scope: "tenant", AccountID: scope.accountID, Action: action, EntityType: entity, EntityID: id, Outcome: "success", OccurredAt: time.Now().UTC(), SourceService: "go-api",
	})
}
