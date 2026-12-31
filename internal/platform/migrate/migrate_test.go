package migrate_test

import (
	"context"
	"strings"
	"testing"

	"busvoyage/internal/platform/migrate"
	"busvoyage/internal/testdb"
)

// Les dernières migrations se défont et se rejouent sans erreur, avec des données.
func TestLastMigrationsRoundTrip(t *testing.T) {
	db := testdb.New(t)
	url := strings.Replace(db.Pool.Config().ConnString(), "busvoyage_app", "busvoyage_owner", 1)
	ctx := context.Background()
	for range 2 {
		if err := migrate.Down(ctx, url); err != nil {
			t.Fatal(err)
		}
	}
	if err := migrate.Up(ctx, url); err != nil {
		t.Fatal(err)
	}
}
