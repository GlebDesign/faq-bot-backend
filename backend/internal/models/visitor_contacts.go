package models

import "time"

type VerifiedWidgetSession struct {
	AccountID      string
	AgentID        string
	VisitorID      string
	ConversationID string
	ConsentVersion string
}

type VisitorContactCreate struct {
	MessageID      string
	Contact        string
	Consent        bool
	ConsentVersion string
}

type VisitorContact struct {
	ID             string
	AgentID        string
	ConversationID string
	MessageID      string
	Contact        string
	ConsentVersion string
	Status         string
	CreatedAt      time.Time
}

type VisitorContactMutation struct {
	Request   VisitorContact
	OldStatus string
	ChangedAt time.Time
}
