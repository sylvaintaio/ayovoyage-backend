// Package testdb crée une base PostgreSQL jetable pour les tests d'intégration.
//
// TEST_DATABASE_ADMIN_URL : connexion superutilisateur à un serveur de test où les rôles de
// deploy/postgres/init existent (jamais la base de production). Absente : tests ignorés.
package testdb

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"busvoyage/internal/platform/database"
	"busvoyage/internal/platform/migrate"
	"busvoyage/internal/seed"
	"busvoyage/internal/store"
)

// New renvoie une base migrée et remplie avec le jeu de démonstration, supprimée à la fin du test.
func New(t *testing.T) *database.DB {
	t.Helper()
	admin := os.Getenv("TEST_DATABASE_ADMIN_URL")
	if admin == "" {
		t.Skip("TEST_DATABASE_ADMIN_URL absente : test d'intégration ignoré")
	}
	ctx := context.Background()
	name := "bvtest_" + strings.ReplaceAll(uuid.NewString()[:13], "-", "")
	exec := func(url string, sql ...string) {
		t.Helper()
		c, err := pgx.Connect(ctx, url)
		if err != nil {
			t.Fatalf("connexion à la base de test : %v", err)
		}
		defer func() { _ = c.Close(ctx) }()
		for _, s := range sql {
			if _, err := c.Exec(ctx, s); err != nil {
				t.Fatalf("%s : %v", s, err)
			}
		}
	}
	in := func(role string) string {
		u, err := url.Parse(admin)
		if err != nil {
			t.Fatal(err)
		}
		u.Path = "/" + name
		if role != "" {
			q := u.Query()
			q.Set("options", "-crole="+role)
			u.RawQuery = q.Encode()
		}
		return u.String()
	}
	exec(admin, "CREATE DATABASE "+name+" OWNER busvoyage_owner")
	t.Cleanup(func() { exec(admin, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)") })
	exec(in(""), "ALTER SCHEMA public OWNER TO busvoyage_owner", "GRANT USAGE ON SCHEMA public TO busvoyage_app",
		"ALTER DEFAULT PRIVILEGES FOR ROLE busvoyage_owner IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO busvoyage_app",
		"ALTER DEFAULT PRIVILEGES FOR ROLE busvoyage_owner IN SCHEMA public GRANT USAGE, SELECT, UPDATE ON SEQUENCES TO busvoyage_app",
		"ALTER DEFAULT PRIVILEGES FOR ROLE busvoyage_owner IN SCHEMA public GRANT EXECUTE ON FUNCTIONS TO busvoyage_app")
	if err := migrate.Up(ctx, in("busvoyage_owner")); err != nil {
		t.Fatalf("migrations : %v", err)
	}
	// Rôle applicatif : Row-Level Security appliquée comme en production.
	db, err := database.Connect(ctx, in("busvoyage_app"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Pool.Close)
	if err := seed.Run(ctx, db); err != nil {
		t.Fatalf("données de démonstration : %v", err)
	}
	return db
}

// One lit une valeur (portée système).
func One[T any](t *testing.T, db *database.DB, sql string, args ...any) T {
	t.Helper()
	var v T
	Sys(t, db, func(ctx context.Context, tx pgx.Tx) error { return tx.QueryRow(ctx, sql, args...).Scan(&v) })
	return v
}

// Exec exécute une requête (portée système).
func Exec(t *testing.T, db *database.DB, sql string, args ...any) {
	t.Helper()
	Sys(t, db, func(ctx context.Context, tx pgx.Tx) error { _, err := tx.Exec(ctx, sql, args...); return err })
}

// Sys exécute fn dans une transaction de portée système.
func Sys(t *testing.T, db *database.DB, fn func(ctx context.Context, tx pgx.Tx) error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := db.Tx(ctx, database.System(), func(tx pgx.Tx, _ *store.Queries) error { return fn(ctx, tx) }); err != nil {
		t.Fatal(fmt.Errorf("base de test : %w", err))
	}
}
