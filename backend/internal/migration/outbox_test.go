package migration

import (
	"context"
	"net/url"
	"path/filepath"
	"testing"

	"faqbot/backend/internal/db"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database/postgres"
)

func TestOutboxUpgradeDownUp(t *testing.T) {
	dsn, pool := database(t)
	dir := t.TempDir()
	files, err := filepath.Glob("../../migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if filepath.Base(file) >= "000017" {
			continue
		}
		copyMigrations(t, dir, filepath.Base(file))
	}
	if err := Apply(context.Background(), dsn, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec("INSERT INTO accounts(id) VALUES(gen_random_uuid())"); err != nil {
		t.Fatal(db.WrapError("seed account", err))
	}
	for range 2 {
		if err := Apply(context.Background(), dsn, "../../migrations"); err != nil {
			t.Fatal(err)
		}
	}
	schemaVersion(t, pool, 18)
	conn, err := pool.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	driver, err := postgres.WithConnection(context.Background(), conn, &postgres.Config{})
	if err != nil {
		t.Fatal(db.WrapError("migration driver", err))
	}
	abs, err := filepath.Abs("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	runner, err := migrate.NewWithDatabaseInstance((&url.URL{Scheme: "file", Path: abs}).String(), "postgres", driver)
	if err != nil {
		t.Fatal(db.WrapError("migration runner", err))
	}
	if err := runner.Steps(-2); err != nil {
		t.Fatal(db.WrapError("downgrade", err))
	}
	schemaVersion(t, pool, 16)
	if err := runner.Steps(2); err != nil {
		t.Fatal(db.WrapError("upgrade", err))
	}
	sourceErr, dbErr := runner.Close()
	if sourceErr != nil || dbErr != nil {
		t.Fatal(db.WrapError("close migration", sourceErr), db.WrapError("close migration", dbErr))
	}
	schemaVersion(t, pool, 18)
	var count int
	if err := pool.QueryRow("SELECT count(*) FROM accounts").Scan(&count); err != nil || count != 1 {
		t.Fatal("data changed", db.WrapError("read accounts", err))
	}
}
