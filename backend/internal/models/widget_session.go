package models

import "time"

type PublishedWidget struct {
	AccountID      string
	AgentID        string
	CompanyName    string
	ConfigRevision int64
	Config         []byte
	OriginAllowed  bool
}

type WidgetSession struct {
	Token          string
	ExpiresAt      time.Time
	ConversationID string
	ConfigRevision int64
	Config         WidgetConfig
	ConsentVersion string
	ConsentText    string
}
