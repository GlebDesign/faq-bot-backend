package models

import "time"

type PlatformPermissions struct {
	Packages bool `json:"manage_packages"`
	Support  bool `json:"manage_support"`
}

type PlatformItem struct {
	ID          string    `json:"id"`
	AccountID   string    `json:"account_id"`
	Status      string    `json:"status"`
	CreatedAt   time.Time `json:"created_at"`
	PackageID   string    `json:"package_id,omitempty"`
	Requests    int       `json:"request_count,omitempty"`
	Reason      *string   `json:"reason,omitempty"`
	Category    string    `json:"category,omitempty"`
	AgentID     *string   `json:"agent_id,omitempty"`
	Description string    `json:"description,omitempty"`
}

type PlatformPage struct {
	Items []PlatformItem `json:"items"`
	Next  *string        `json:"next_cursor"`
}

type PlatformQuery struct {
	Support             bool
	Status, ID, AfterID string
	AfterTime           time.Time
	Limit               int
}
