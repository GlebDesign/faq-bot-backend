package models

import "time"

type Package struct {
	ID       string
	Name     string
	Requests int64
}

type PackageRequest struct {
	ID        string
	PackageID string
	Requests  int64
	Status    string
	Reason    *string
	CreatedAt time.Time
}

type PackageDecision struct {
	Status         string
	Reason         string
	BasisKind      string
	BasisReference string
	ServiceCode    string
}

type QuotaBalance struct {
	Available       int64
	Reserved        int64
	ExpiresAt       *time.Time
	AllocationCount int64
	Allocated       int64
	Consumed        int64
}
