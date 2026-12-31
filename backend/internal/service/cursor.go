package service

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

func encodeSignedCursor(key []byte, domain string, page any) (*string, error) {
	payload, err := json.Marshal(page)
	if err != nil {
		return nil, fmt.Errorf("encode cursor: %w", err)
	}
	encoding := base64.RawURLEncoding
	out := encoding.EncodeToString(payload) + "." + encoding.EncodeToString(cursorMAC(key, domain, payload))
	return &out, nil
}

func decodeSignedCursor(key []byte, domain, cursor string, page any) bool {
	payloadPart, sigPart, ok := strings.Cut(cursor, ".")
	if !ok {
		return false
	}
	encoding := base64.RawURLEncoding.Strict()
	payload, err := encoding.DecodeString(payloadPart)
	if err != nil {
		return false
	}
	sig, err := encoding.DecodeString(sigPart)
	return err == nil && hmac.Equal(sig, cursorMAC(key, domain, payload)) && json.Unmarshal(payload, page) == nil
}

func cursorMAC(key []byte, domain string, payload []byte) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(domain + "\x00"))
	_, _ = mac.Write(payload)
	return mac.Sum(nil)
}

type accountCursor struct {
	AccountID string    `json:"account"`
	ID        string    `json:"id"`
	CreatedAt time.Time `json:"created_at"`
}

func decodeAccountCursor(key []byte, domain, accountID string, limit int, cursor string) (accountCursor, bool) {
	if limit < 1 || limit > 100 || len(cursor) > 512 || strings.ContainsAny(cursor, "\r\n") {
		return accountCursor{}, false
	}
	if cursor == "" {
		return accountCursor{AccountID: accountID}, true
	}
	var pos accountCursor
	ok := decodeSignedCursor(key, domain, cursor, &pos) &&
		pos.AccountID == accountID && auditUUID.MatchString(pos.ID) && !pos.CreatedAt.IsZero()
	return pos, ok
}
