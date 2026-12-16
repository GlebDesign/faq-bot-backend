package memory

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"sync"

	"faqbot/backend/internal/service"
)

var (
	ErrExists = errors.New("object already exists")
	ErrObject = errors.New("object unavailable")
)

type object struct {
	token string
	data  []byte
}

type Store struct {
	mu      sync.Mutex
	objects map[string]object
}

func (s *Store) Create(ctx context.Context, key string, r io.Reader, size int64, _ string) (service.DocumentObject, error) {
	if size < 1 || size > service.DocumentUploadLimit {
		return service.DocumentObject{}, ErrObject
	}
	data, err := io.ReadAll(io.LimitReader(r, size+1))
	if err != nil {
		return service.DocumentObject{}, err
	}
	if err := ctx.Err(); err != nil {
		return service.DocumentObject{}, err
	}
	if int64(len(data)) != size {
		return service.DocumentObject{}, ErrObject
	}
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return service.DocumentObject{}, err
	}
	t := hex.EncodeToString(token[:])
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return service.DocumentObject{}, err
	}
	if s.objects == nil {
		s.objects = make(map[string]object)
	}
	if _, ok := s.objects[key]; ok {
		return service.DocumentObject{}, ErrExists
	}
	s.objects[key] = object{token: t, data: data}
	return service.DocumentObject{Key: key, Token: t}, nil
}

func (s *Store) Delete(ctx context.Context, obj service.DocumentObject) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	v, ok := s.objects[obj.Key]
	if !ok || v.token != obj.Token || obj.Token == "" {
		return ErrObject
	}
	delete(s.objects, obj.Key)
	return nil
}

func (s *Store) ReadForTest(key string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.objects[key]
	return append([]byte(nil), v.data...), ok
}
