package repository

import "database/sql"

type DocumentUploads struct{ pool *sql.DB }

func NewDocumentUploads(pool *sql.DB) *DocumentUploads {
	return &DocumentUploads{pool: pool}
}
