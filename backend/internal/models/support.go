package models

import "time"

type SupportTicketCreate struct {
	Category    string
	AgentID     *string
	Description string
}

type SupportTicket struct {
	SupportTicketCreate
	ID        string
	Status    string
	History   []SupportStatusEvent
	CreatedAt time.Time
}

type SupportStatusEvent struct {
	Status    string    `json:"status"`
	ChangedAt time.Time `json:"changed_at"`
}

type SupportMutation struct {
	Ticket    SupportTicket
	AccountID string
	OldStatus string
	Replayed  bool
}
