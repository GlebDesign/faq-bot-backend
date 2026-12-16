package service

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"strings"
	"testing"

	"faqbot/backend/internal/models"
)

const uploadAccount = "00000000-0000-4000-8000-000000000001"
const uploadAgent = "00000000-0000-4000-8000-000000000002"
const uploadOtherAgent = "00000000-0000-4000-8000-000000000003"
const uploadOtherAccount = "00000000-0000-4000-8000-000000000004"
const wordType = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"

type uploadTestAgents struct{}

func (uploadTestAgents) Get(_ context.Context, _ *sql.Tx, account, agent string, _ bool) (models.Agent, error) {
	if account == uploadAccount && (agent == uploadAgent || agent == uploadOtherAgent) || account == uploadOtherAccount && agent == uploadOtherAccount {
		return models.Agent{}, nil
	}
	return models.Agent{}, ErrAgentNotFound
}

type uploadTestStorage struct {
	objects     map[string][]byte
	createErr   error
	finalizeErr error
	deleteErr   error
	deleted     string
}

func (s *uploadTestStorage) Create(ctx context.Context, key string, r io.Reader, _ int64, _ string) (DocumentObject, error) {
	if s.createErr != nil {
		return DocumentObject{}, s.createErr
	}
	b, err := io.ReadAll(r)
	if err != nil {
		return DocumentObject{}, err
	}
	if err := ctx.Err(); err != nil {
		return DocumentObject{}, err
	}
	if s.objects == nil {
		s.objects = map[string][]byte{}
	}
	if _, ok := s.objects[key]; ok {
		return DocumentObject{}, errors.New("exists")
	}
	s.objects[key] = b
	return DocumentObject{Key: key, Token: key}, s.finalizeErr
}

func (s *uploadTestStorage) Delete(ctx context.Context, obj DocumentObject) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.deleted = obj.Key
	if s.deleteErr != nil {
		return s.deleteErr
	}
	delete(s.objects, obj.Key)
	return nil
}

type uploadTestStore struct {
	err    error
	last   DocumentUploadRecord
	cancel context.CancelFunc
}

func (s *uploadTestStore) SaveUpload(_ context.Context, in DocumentUploadRecord) error {
	s.last = in
	if s.cancel != nil {
		s.cancel()
	}
	return s.err
}

type uploadErrorReader struct{ err error }

func (r uploadErrorReader) Read([]byte) (int, error) { return 0, r.err }

func TestDocumentUploadValidation(t *testing.T) {
	storage := &uploadTestStorage{}
	store := &uploadTestStore{}
	u := NewDocumentUploads(storage, uploadTestAgents{})
	scope := Scope{accountID: uploadAccount, actorID: uploadAgent, role: "owner"}
	readerErr := errors.New("reader failed")
	cases := []struct {
		name, media string
		reader      io.Reader
		want        error
	}{
		{"empty", "text/plain", strings.NewReader(""), ErrUploadEmpty},
		{"bad type", "image/png", strings.NewReader("abc"), ErrUploadType},
		{"wrong pdf", "application/pdf", strings.NewReader("hello"), ErrUploadType},
		{"truncated pdf", "application/pdf", strings.NewReader("%PDF-1.7"), ErrUploadType},
		{"pdf as text", "text/plain", strings.NewReader("%PDF-1.7"), ErrUploadType},
		{"binary text", "text/plain", strings.NewReader("a\x00b"), ErrUploadType},
		{"invalid utf8", "text/plain", strings.NewReader("\xff"), ErrUploadType},
		{"zip only", wordType, strings.NewReader("PK\x03\x04"), ErrUploadType},
		{"oversize", "text/plain", io.LimitReader(zeroUploadReader{}, DocumentUploadLimit+1), ErrUploadTooLarge},
		{"reader error", "text/plain", io.MultiReader(strings.NewReader("partial"), uploadErrorReader{readerErr}), readerErr},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := uploadForTest(u, store, t.Context(), scope, uploadAgent, tc.media, tc.reader)
			if !errors.Is(err, tc.want) || len(storage.objects) != 0 {
				t.Fatalf("got %v, objects %d", err, len(storage.objects))
			}
		})
	}
	for _, size := range []int{1, int(DocumentUploadLimit)} {
		data := bytes.Repeat([]byte("a"), size)
		rec, err := uploadForTest(u, store, t.Context(), scope, uploadAgent, "text/plain", bytes.NewReader(data))
		if err != nil || !bytes.Equal(storage.objects[rec.StorageKey], data) || rec != store.last {
			t.Fatalf("size %d: %v", size, err)
		}
	}
}

type zeroUploadReader struct{}

func (zeroUploadReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestDocumentUploadScopeAndCompensation(t *testing.T) {
	storage := &uploadTestStorage{}
	store := &uploadTestStore{}
	u := NewDocumentUploads(storage, uploadTestAgents{})
	scope := Scope{accountID: uploadAccount, actorID: uploadAgent, role: "admin"}
	for _, agent := range []string{uploadAgent, uploadOtherAgent} {
		rec, err := uploadForTest(u, store, t.Context(), scope, agent, "text/plain", strings.NewReader("original"))
		if err != nil || !strings.HasPrefix(rec.StorageKey, "knowledge/"+uploadAccount+"/"+agent+"/") {
			t.Fatal("scope upload", err)
		}
	}
	other := Scope{accountID: uploadOtherAccount, actorID: uploadAgent, role: "owner"}
	if _, err := uploadForTest(u, store, t.Context(), other, uploadAgent, "text/plain", strings.NewReader("x")); !errors.Is(err, ErrAgentNotFound) {
		t.Fatal("foreign agent", err)
	}
	if _, err := uploadForTest(u, store, t.Context(), scope, "../../foreign", "text/plain", strings.NewReader("x")); !errors.Is(err, ErrAgentNotFound) {
		t.Fatal("path accepted", err)
	}
	scope.role = "member"
	if _, err := uploadForTest(u, store, t.Context(), scope, uploadAgent, "text/plain", strings.NewReader("x")); !errors.Is(err, ErrForbidden) {
		t.Fatal("role accepted", err)
	}
	scope.role = "owner"
	sqlErr := errors.New("sql failed")
	cleanupErr := errors.New("cleanup failed")
	ctx, cancel := context.WithCancel(t.Context())
	store.err, store.cancel = sqlErr, cancel
	_, err := uploadForTest(u, store, ctx, scope, uploadAgent, "text/plain", strings.NewReader("new"))
	if !errors.Is(err, sqlErr) || len(storage.objects) != 2 || storage.deleted != store.last.StorageKey {
		t.Fatal("cleanup failed", err)
	}
	store.cancel = nil
	storage.deleteErr = cleanupErr
	_, err = uploadForTest(u, store, t.Context(), scope, uploadAgent, "text/plain", strings.NewReader("new"))
	if !errors.Is(err, sqlErr) || !errors.Is(err, cleanupErr) || len(storage.objects) != 3 {
		t.Fatal("lost cleanup cause", err)
	}
	store.err = ErrUploadUncertain
	_, err = uploadForTest(u, store, t.Context(), scope, uploadAgent, "text/plain", strings.NewReader("new"))
	if !errors.Is(err, ErrUploadUncertain) || len(storage.objects) != 4 {
		t.Fatal("uncertain commit deleted", err)
	}
	for _, data := range storage.objects {
		if string(data) != "original" && string(data) != "new" {
			t.Fatal("object changed")
		}
	}
}

func TestDocumentUploadStorageAndCancellation(t *testing.T) {
	failure := errors.New("storage failed")
	storage := &uploadTestStorage{createErr: failure}
	store := &uploadTestStore{}
	u := NewDocumentUploads(storage, uploadTestAgents{})
	scope := Scope{accountID: uploadAccount, actorID: uploadAgent, role: "owner"}
	_, err := uploadForTest(u, store, t.Context(), scope, uploadAgent, "application/pdf", strings.NewReader("%PDF-1.7\n%%EOF"))
	if !errors.Is(err, failure) || store.last.DocumentID != "" {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = uploadForTest(u, store, ctx, scope, uploadAgent, "text/plain", strings.NewReader("abc"))
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestDocumentUploadWord(t *testing.T) {
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for name, content := range map[string]string{
		"[Content_Types].xml": `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Override PartName="/word/document.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/></Types>`,
		"word/document.xml":   `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"/>`,
	} {
		w, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, content); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	storage := &uploadTestStorage{}
	store := &uploadTestStore{}
	u := NewDocumentUploads(storage, uploadTestAgents{})
	scope := Scope{accountID: uploadAccount, actorID: uploadAgent, role: "owner"}
	rec, err := uploadForTest(u, store, t.Context(), scope, uploadAgent, wordType, bytes.NewReader(b.Bytes()))
	if err != nil || !bytes.Equal(storage.objects[rec.StorageKey], b.Bytes()) {
		t.Fatal("word upload", err)
	}
}

func TestDocumentUploadFinalizeFailure(t *testing.T) {
	failure := errors.New("provider secret")
	cleanupFailure := errors.New("delete secret")
	storage := &uploadTestStorage{finalizeErr: failure}
	store := &uploadTestStore{}
	u := NewDocumentUploads(storage, uploadTestAgents{})
	scope := Scope{accountID: uploadAccount, actorID: uploadAgent, role: "owner"}
	_, err := uploadForTest(u, store, t.Context(), scope, uploadAgent, "text/plain", strings.NewReader("abc"))
	if !errors.Is(err, failure) || len(storage.objects) != 0 || store.last.DocumentID != "" {
		t.Fatal("finalize cleanup", err)
	}
	storage.deleteErr = cleanupFailure
	_, err = uploadForTest(u, store, t.Context(), scope, uploadAgent, "text/plain", strings.NewReader("abc"))
	if !errors.Is(err, failure) || !errors.Is(err, cleanupFailure) || strings.Contains(err.Error(), "secret") {
		t.Fatal("unsafe or missing error", err)
	}
}

func uploadForTest(u *DocumentUploads, store *uploadTestStore, ctx context.Context, scope Scope, agent, media string, src io.Reader) (DocumentUploadRecord, error) {
	out, obj, err := u.Prepare(ctx, scope, agent, media, src, false)
	if err != nil {
		return DocumentUploadRecord{}, err
	}
	if err := store.SaveUpload(ctx, out); err != nil {
		if errors.Is(err, ErrUploadUncertain) {
			return DocumentUploadRecord{}, err
		}
		return DocumentUploadRecord{}, errors.Join(err, u.cleanup(ctx, obj))
	}
	return out, nil
}
