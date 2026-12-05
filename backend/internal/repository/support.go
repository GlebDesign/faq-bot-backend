package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/models"
	"faqbot/backend/internal/service"
)

type Support struct{ pool *sql.DB }

func NewSupport(pool *sql.DB) *Support { return &Support{pool: pool} }

const supportTicketColumns = "t.id, t.category, t.agent_id, t.description, t.created_at"

const supportHistory = `SELECT jsonb_agg(jsonb_build_object('status', h.status, 'changed_at', h.changed_at) ORDER BY h.position)
	FROM support_ticket_history AS h WHERE h.ticket_id = t.id`

func (s *Support) List(ctx context.Context, account string, limit int, afterID string, afterTime time.Time) ([]models.SupportTicket, error) {
	query := `SELECT ` + supportTicketColumns + `, (` + supportHistory + `)
	FROM (SELECT * FROM support_tickets WHERE account_id = $1`
	args := []any{account, limit}
	if afterID != "" {
		query += " AND (created_at, id) < ($3, $4)"
		args = append(args, afterTime, afterID)
	}
	query += " ORDER BY created_at DESC, id DESC LIMIT $2) AS t ORDER BY t.created_at DESC, t.id DESC"
	rows, err := s.pool.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, db.WrapError("list support tickets", err)
	}
	defer func() { _ = rows.Close() }()
	items := make([]models.SupportTicket, 0)
	for rows.Next() {
		item, err := scanSupportTicket(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, db.WrapError("read support ticket rows", rows.Err())
}

func (s *Support) Get(ctx context.Context, account, id string) (models.SupportTicket, error) {
	query := "SELECT " + supportTicketColumns + ", (" + supportHistory + ") FROM support_tickets AS t WHERE t.account_id = $1 AND t.id = $2"
	return scanSupportTicket(s.pool.QueryRowContext(ctx, query, account, id))
}

func (s *Support) Create(ctx context.Context, tx *sql.Tx, account, actor, id, operation string, key []byte, in models.SupportTicketCreate) (models.SupportMutation, error) {
	row := tx.QueryRowContext(ctx, "SELECT * FROM create_support_ticket($1,$2,$3,$4,$5,$6,$7,$8)",
		account, actor, key, id, operation, in.Category, in.AgentID, in.Description)
	return readSupportMutation(ctx, tx, row)
}

func (s *Support) ChangeStatus(ctx context.Context, tx *sql.Tx, account, actor, id, operation string, key []byte, status string) (models.SupportMutation, error) {
	row := tx.QueryRowContext(ctx, "SELECT * FROM change_support_ticket_status($1,$2,$3,NULLIF($4,'')::uuid,$5,NULLIF($6,''))",
		account, actor, key, id, operation, status)
	return readSupportMutation(ctx, tx, row)
}

func readSupportMutation(ctx context.Context, tx *sql.Tx, row *sql.Row) (models.SupportMutation, error) {
	var result string
	var id, account, oldStatus sql.NullString
	var position sql.NullInt64
	if err := row.Scan(&result, &id, &account, &position, &oldStatus); err != nil {
		return models.SupportMutation{}, db.WrapError("mutate support ticket", err)
	}
	switch result {
	case "forbidden":
		return models.SupportMutation{}, service.ErrForbidden
	case "invalid":
		return models.SupportMutation{}, service.ErrInvalidSupport
	case "not_found":
		return models.SupportMutation{}, service.ErrSupportNotFound
	case "key_conflict":
		return models.SupportMutation{}, service.ErrIdempotencyConflict
	case "state_conflict":
		return models.SupportMutation{}, service.ErrSupportStateConflict
	case "applied", "replayed":
		query := "SELECT " + supportTicketColumns + ", (" + supportHistory + " AND h.position <= $3)" +
			" FROM support_tickets AS t WHERE t.account_id = $1 AND t.id = $2"
		ticket, err := scanSupportTicket(tx.QueryRowContext(ctx, query, account.String, id.String, position.Int64))
		return models.SupportMutation{Ticket: ticket, AccountID: account.String, OldStatus: oldStatus.String, Replayed: result == "replayed"}, err
	default:
		return models.SupportMutation{}, errors.New("unexpected support mutation result")
	}
}

func scanSupportTicket(row interface{ Scan(...any) error }) (models.SupportTicket, error) {
	var item models.SupportTicket
	var history []byte
	err := row.Scan(&item.ID, &item.Category, &item.AgentID, &item.Description, &item.CreatedAt, &history)
	if errors.Is(err, sql.ErrNoRows) {
		return item, service.ErrSupportNotFound
	}
	if err != nil {
		return item, db.WrapError("read support ticket", err)
	}
	if err := json.Unmarshal(history, &item.History); err != nil {
		return item, db.WrapError("decode support ticket history", err)
	}
	if len(item.History) == 0 {
		return item, errors.New("missing support ticket history")
	}
	item.Status = item.History[len(item.History)-1].Status
	return item, nil
}
