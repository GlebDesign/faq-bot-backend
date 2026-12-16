package service

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mime"
	"os"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"faqbot/backend/internal/models"
)

const DocumentUploadLimit int64 = 10 << 20

var (
	ErrUploadTooLarge  = errors.New("document exceeds upload limit")
	ErrUploadType      = errors.New("unsupported document type")
	ErrUploadEmpty     = errors.New("empty document")
	ErrUploadUncertain = errors.New("document commit outcome unknown")
)

type DocumentObject struct {
	Key   string
	Token string
}

type DocumentStorage interface {
	Create(context.Context, string, io.Reader, int64, string) (DocumentObject, error)
	Delete(context.Context, DocumentObject) error
}

type DocumentUploadRecord struct {
	AccountID  string
	AgentID    string
	DocumentID string
	Version    int64
	StorageKey string
}

type DocumentUploadStore interface {
	SaveUpload(context.Context, DocumentUploadRecord) error
}

type uploadAgents interface {
	Get(context.Context, *sql.Tx, string, string, bool) (models.Agent, error)
}

type DocumentUploads struct {
	storage DocumentStorage
	store   DocumentUploadStore
	agents  uploadAgents
}

func NewDocumentUploads(storage DocumentStorage, store DocumentUploadStore, agents uploadAgents) *DocumentUploads {
	return &DocumentUploads{storage: storage, store: store, agents: agents}
}

func uploadID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate upload identity: %w", err)
	}
	b[6] = b[6]&15 | 64
	b[8] = b[8]&63 | 128
	s := hex.EncodeToString(b[:])
	return s[:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:20] + "-" + s[20:], nil
}

func (u *DocumentUploads) Upload(ctx context.Context, scope Scope, agentID, declared string, src io.Reader) (DocumentUploadRecord, error) {
	var out DocumentUploadRecord
	if err := scope.authorizeOwnerOrAdmin(); err != nil {
		return out, err
	}
	if !auditUUID.MatchString(agentID) {
		return out, ErrAgentNotFound
	}
	if _, err := u.agents.Get(ctx, nil, scope.accountID, agentID, false); err != nil {
		return out, err
	}
	if src == nil {
		return out, ErrUploadEmpty
	}
	media, _, err := mime.ParseMediaType(declared)
	if err != nil || (media != "application/pdf" && media != "text/plain" && media != "application/vnd.openxmlformats-officedocument.wordprocessingml.document") {
		return out, ErrUploadType
	}
	f, err := os.CreateTemp("", "faq-upload-*")
	if err != nil {
		return out, fmt.Errorf("create upload spool: %w", err)
	}
	defer func() { _ = f.Close(); _ = os.Remove(f.Name()) }()
	n, err := io.Copy(f, io.LimitReader(contextReader{ctx, src}, DocumentUploadLimit+1))
	if err != nil {
		return out, &uploadError{"read upload", err}
	}
	if n > DocumentUploadLimit {
		return out, ErrUploadTooLarge
	}
	if n == 0 {
		return out, ErrUploadEmpty
	}
	if err := validateDocument(f, n, media); err != nil {
		return out, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return out, fmt.Errorf("rewind upload: %w", err)
	}
	docID, err := uploadID()
	if err != nil {
		return out, err
	}
	attempt, err := uploadID()
	if err != nil {
		return out, err
	}
	key := "knowledge/" + scope.accountID + "/" + agentID + "/" + docID + "/1/" + attempt
	obj, err := u.storage.Create(ctx, key, contextReader{ctx, f}, n, media)
	if err != nil {
		createErr := &uploadError{"create document object", err}
		if obj.Key == key && obj.Token != "" {
			return out, errors.Join(createErr, u.cleanup(ctx, obj))
		}
		return out, createErr
	}
	if obj.Key != key || obj.Token == "" {
		return out, errors.New("invalid document storage receipt")
	}
	out = DocumentUploadRecord{AccountID: scope.accountID, AgentID: agentID, DocumentID: docID, Version: 1, StorageKey: key}
	if err := u.store.SaveUpload(ctx, out); err != nil {
		if errors.Is(err, ErrUploadUncertain) {
			return DocumentUploadRecord{}, err
		}
		return DocumentUploadRecord{}, errors.Join(fmt.Errorf("save document upload: %w", err), u.cleanup(ctx, obj))
	}
	return out, nil
}

func (u *DocumentUploads) cleanup(ctx context.Context, obj DocumentObject) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := u.storage.Delete(cleanup, obj); err != nil {
		return &uploadError{"delete upload object", err}
	}
	return nil
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func validateDocument(f *os.File, size int64, media string) error {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("seek upload: %w", err)
	}
	switch media {
	case "application/pdf":
		var header [5]byte
		if _, err := io.ReadFull(f, header[:]); err != nil || !bytes.Equal(header[:], []byte("%PDF-")) {
			return ErrUploadType
		}
		tailSize := min(size, 1024)
		tail := make([]byte, tailSize)
		if _, err := f.ReadAt(tail, size-tailSize); err != nil {
			return fmt.Errorf("read PDF trailer: %w", err)
		}
		if !bytes.Contains(tail, []byte("%%EOF")) {
			return ErrUploadType
		}
	case "text/plain":
		header, _ := bufio.NewReader(f).Peek(5)
		if bytes.Equal(header, []byte("%PDF-")) || bytes.HasPrefix(header, []byte("PK\x03\x04")) {
			return ErrUploadType
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return fmt.Errorf("seek text upload: %w", err)
		}
		r := bufio.NewReader(f)
		for {
			c, n, err := r.ReadRune()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return fmt.Errorf("read text upload: %w", err)
			}
			if c == 0 || c == utf8.RuneError && n == 1 || c < 32 && c != '\n' && c != '\r' && c != '\t' {
				return ErrUploadType
			}
		}
	default:
		z, err := zip.NewReader(f, size)
		if err != nil {
			return ErrUploadType
		}
		var types, document bool
		for _, entry := range z.File {
			name := entry.Name
			if strings.Contains(name, "\\") || strings.HasPrefix(name, "/") || path.Clean(name) != strings.TrimSuffix(name, "/") || strings.HasPrefix(name, "../") || name == ".." {
				return ErrUploadType
			}
			if name == "[Content_Types].xml" {
				if types {
					return ErrUploadType
				}
				types = true
				if entry.UncompressedSize64 > 256<<10 {
					return ErrUploadType
				}
				r, err := entry.Open()
				if err != nil {
					return ErrUploadType
				}
				data, readErr := io.ReadAll(io.LimitReader(r, (256<<10)+1))
				closeErr := r.Close()
				if readErr != nil || closeErr != nil || len(data) > 256<<10 || !isWordContentTypes(data) {
					return ErrUploadType
				}
			}
			if name == "word/document.xml" {
				if document {
					return ErrUploadType
				}
				document = true
				r, err := entry.Open()
				if err != nil {
					return ErrUploadType
				}
				decoder := xml.NewDecoder(io.LimitReader(r, 64<<10))
				var root xml.StartElement
				for {
					token, err := decoder.Token()
					if err != nil {
						_ = r.Close()
						return ErrUploadType
					}
					if start, ok := token.(xml.StartElement); ok {
						root = start
						break
					}
				}
				closeErr := r.Close()
				if closeErr != nil || root.Name.Local != "document" || root.Name.Space != "http://schemas.openxmlformats.org/wordprocessingml/2006/main" {
					return ErrUploadType
				}
			}
		}
		if !types || !document {
			return ErrUploadType
		}
	}
	return nil
}

func isWordContentTypes(data []byte) bool {
	var types struct {
		XMLName   xml.Name `xml:"http://schemas.openxmlformats.org/package/2006/content-types Types"`
		Overrides []struct {
			Name string `xml:"PartName,attr"`
			Type string `xml:"ContentType,attr"`
		} `xml:"Override"`
	}
	if xml.Unmarshal(data, &types) != nil {
		return false
	}
	for _, part := range types.Overrides {
		if part.Name == "/word/document.xml" && part.Type == "application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml" {
			return true
		}
	}
	return false
}

type uploadError struct {
	message string
	cause   error
}

func (e *uploadError) Error() string { return e.message }
func (e *uploadError) Unwrap() error { return e.cause }
