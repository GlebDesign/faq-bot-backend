package postgres

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/service"
)

type Originals struct {
	pool  *sql.DB
	slots chan struct{}
}

func NewOriginals(pool *sql.DB) *Originals {
	return &Originals{pool: pool, slots: make(chan struct{}, 4)}
}

func (s *Originals) Create(ctx context.Context, key string, src io.Reader, size int64, media string) (service.DocumentObject, error) {
	if size < 1 || size > service.DocumentUploadLimit {
		return service.DocumentObject{}, errors.New("invalid document object size")
	}
	select {
	case <-ctx.Done():
		return service.DocumentObject{}, ctx.Err()
	case s.slots <- struct{}{}:
	}
	defer func() { <-s.slots }()
	content, err := io.ReadAll(io.LimitReader(src, size+1))
	if err != nil {
		return service.DocumentObject{}, err
	}
	if int64(len(content)) != size {
		return service.DocumentObject{}, errors.New("document object size mismatch")
	}
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return service.DocumentObject{}, err
	}
	obj := service.DocumentObject{Key: key, Token: hex.EncodeToString(token[:])}
	_, err = s.pool.ExecContext(ctx, `INSERT INTO document_originals(storage_key, receipt, media_type, content)
 VALUES ($1, $2, $3, $4)`, key, obj.Token, media, content)
	return obj, db.WrapError("store document original", err)
}

func (s *Originals) Delete(ctx context.Context, obj service.DocumentObject) error {
	_, err := s.pool.ExecContext(ctx, `DELETE FROM document_originals
 WHERE storage_key=$1 AND receipt=$2 AND NOT EXISTS (
  SELECT 1 FROM document_versions WHERE storage_key=$1
 )`, obj.Key, obj.Token)
	return db.WrapError("delete unreferenced document original", err)
}
