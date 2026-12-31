package service

import (
	"testing"
	"time"
)

func TestAccountCursorRequiresAccount(t *testing.T) {
	key := []byte("cursor-fixture")
	for _, domain := range []string{supportCursorDomain, visitorContactCursorDomain} {
		fields := map[string]any{"id": "00000000-0000-4000-8000-000000000001", "created_at": time.Now()}
		for _, account := range []any{"missing", nil, "other", "current"} {
			if account != "missing" {
				fields["account"] = account
			}
			cursor, err := encodeSignedCursor(key, domain, fields)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := decodeAccountCursor(key, domain, "current", 20, *cursor); ok != (account == "current") {
				t.Errorf("%s account %v: accepted=%v", domain, account, ok)
			}
		}
	}
}

func TestPackageCursorRejectsLineBreaks(t *testing.T) {
	p := &Packages{cursorKey: []byte("cursor-fixture")}
	for _, domain := range []string{packageCatalogCursor, packageRequestCursor} {
		cursor, err := encodeSignedCursor(p.cursorKey, domain, accountCursor{AccountID: "current", ID: "00000000-0000-4000-8000-000000000001", CreatedAt: time.Now()})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.position("current", domain, 20, *cursor); err != nil {
			t.Fatal(err)
		}
		for _, bad := range []string{"\r" + *cursor, *cursor + "\n"} {
			if _, err := p.position("current", domain, 20, bad); err != ErrInvalidPackage {
				t.Errorf("%s accepted line break", domain)
			}
		}
	}
}
