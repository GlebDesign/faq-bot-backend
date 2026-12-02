package dto

import "faqbot/backend/internal/models"

type WidgetConfig = models.WidgetConfig

type WidgetSettings struct {
	ConfigRevision          int64        `json:"config_revision"`
	PublishedConfigRevision int64        `json:"published_config_revision"`
	Draft                   WidgetConfig `json:"draft"`
}

type Asset struct {
	ID           string `json:"id"`
	Status       string `json:"status"`
	DetectedType string `json:"detected_type"`
	Size         int64  `json:"size"`
}

type WidgetSessionCreate struct {
	AgentPublicID string `json:"agent_public_id"`
}

type WidgetSession struct {
	SessionToken   string       `json:"session_token"`
	ExpiresAt      string       `json:"expires_at"`
	ConversationID string       `json:"conversation_id"`
	ConfigRevision int64        `json:"config_revision"`
	WidgetConfig   WidgetConfig `json:"widget_config"`
	ConsentVersion string       `json:"consent_version"`
	ConsentText    string       `json:"consent_text"`
}
