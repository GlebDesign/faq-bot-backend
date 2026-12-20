package models

import "time"

type WidgetConfig struct {
	SchemaVersion   int64   `json:"schema_version"`
	Name            string  `json:"name"`
	AvatarAssetID   *string `json:"avatar_asset_id"`
	Greeting        string  `json:"greeting"`
	PrimaryColor    string  `json:"primary_color"`
	BackgroundColor string  `json:"background_color"`
	MessageColor    string  `json:"message_color"`
	TextColor       string  `json:"text_color"`
	FontFamily      string  `json:"font_family"`
	FontSize        int64   `json:"font_size"`
	Radius          int64   `json:"radius"`
	ButtonShape     string  `json:"button_shape"`
	Position        string  `json:"position"`
	OffsetX         int64   `json:"offset_x"`
	OffsetY         int64   `json:"offset_y"`
	IconID          string  `json:"icon_id"`
	Placeholder     string  `json:"placeholder"`
	ButtonLabel     string  `json:"button_label"`
}

type WidgetSettings struct {
	ConfigRevision          int64        `json:"config_revision"`
	PublishedConfigRevision int64        `json:"published_config_revision"`
	Draft                   WidgetConfig `json:"draft"`
}

type Agent struct {
	ID                      string    `json:"id"`
	AccountID               string    `json:"account_id"`
	PublicID                string    `json:"public_id"`
	Name                    string    `json:"name"`
	Website                 string    `json:"website"`
	Description             string    `json:"description"`
	Status                  string    `json:"status"`
	Revision                int64     `json:"revision"`
	KnowledgeRevision       int64     `json:"knowledge_revision"`
	ActiveKnowledgeRevision int64     `json:"active_knowledge_revision"`
	ConfigRevision          int64     `json:"config_revision"`
	PublishedConfigRevision int64     `json:"published_config_revision"`
	PublicSourcesEnabled    bool      `json:"public_sources_enabled"`
	CreatedAt               time.Time `json:"-"`
}

type AgentInput struct {
	Name        string `json:"name"`
	Website     string `json:"website"`
	Description string `json:"description"`
}

type AgentPublication struct {
	KnowledgeRevision    int64
	ConfigRevision       int64
	PublicSourcesEnabled bool
}

type AgentPosition struct {
	CreatedAt time.Time `json:"created_at"`
	ID        string    `json:"id"`
}

type AgentOperation struct {
	ID          string
	AccountID   string
	ActorID     string
	Operation   string
	Resource    string
	KeyHash     []byte
	PayloadHash []byte
	Result      []byte
}

type AgentCleanup struct {
	ID        string  `json:"id"`
	Status    string  `json:"status"`
	ErrorCode *string `json:"error_code"`
}
