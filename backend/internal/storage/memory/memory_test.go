package memory

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"faqbot/backend/internal/service"
)

func TestConcurrentCreateAndOwnership(t *testing.T) {
	var store Store
	var wg sync.WaitGroup
	results := make(chan service.DocumentObject, 16)
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			obj, err := store.Create(t.Context(), "knowledge/key", strings.NewReader("original"), 8, "text/plain")
			if err == nil {
				results <- obj
			} else if !errors.Is(err, ErrExists) {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	close(results)
	var winner service.DocumentObject
	count := 0
	for obj := range results {
		winner = obj
		count++
	}
	if count != 1 {
		t.Fatal("exclusive create", count)
	}
	if err := store.Delete(t.Context(), service.DocumentObject{Key: winner.Key, Token: "foreign"}); !errors.Is(err, ErrObject) {
		t.Fatal("foreign delete", err)
	}
	data, ok := store.ReadForTest(winner.Key)
	if !ok || string(data) != "original" {
		t.Fatal("original lost")
	}
	if err := store.Delete(t.Context(), winner); err != nil {
		t.Fatal(err)
	}
	next, err := store.Create(t.Context(), winner.Key, strings.NewReader("new"), 3, "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(t.Context(), winner); !errors.Is(err, ErrObject) {
		t.Fatal("stale receipt deleted replacement", err)
	}
	if err := store.Delete(t.Context(), next); err != nil {
		t.Fatal(err)
	}
}

func TestIncompleteCreateNeverVisible(t *testing.T) {
	var store Store
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := store.Create(ctx, "key", strings.NewReader("abc"), 3, "text/plain"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := store.Create(t.Context(), "key", strings.NewReader("ab"), 3, "text/plain"); !errors.Is(err, ErrObject) {
		t.Fatal(err)
	}
	if _, ok := store.ReadForTest("key"); ok {
		t.Fatal("partial object visible")
	}
}
