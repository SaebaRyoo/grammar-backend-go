package grammar

import (
	"context"
	"testing"
)

func TestSeedMigrationSkipsUnchangedSources(t *testing.T) {
	store, root := integrationStore(t)
	ctx := context.Background()
	// PostgreSQL assigns a new xmin even when an UPDATE writes the same values.
	versions := func() (rule, scene string) {
		t.Helper()
		err := store.DB.QueryRowContext(ctx, `SELECT
            (SELECT xmin::text FROM grammar_rules WHERE id = 2),
            (SELECT xmin::text FROM training_scenes WHERE id = 'home')`).Scan(&rule, &scene)
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	rule, scene := versions()
	if err := store.Migrate(ctx, root); err != nil {
		t.Fatal(err)
	}
	if r, s := versions(); r != rule || s != scene {
		t.Fatal("unchanged migration rewrote seed rows")
	}
	// Simulate a previous release with a different scene catalog.
	if _, err := store.DB.ExecContext(ctx, "UPDATE grammar_seed_state SET checksum='old' WHERE source='scenes.json'"); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, root); err != nil {
		t.Fatal(err)
	}
	if r, s := versions(); r != rule || s == scene {
		t.Fatal("only the scene catalog should have been refreshed")
	}
}

func TestSeedMarkerRollsBackWithTransaction(t *testing.T) {
	store, _ := integrationStore(t)
	ctx := context.Background()
	source := "rollback-" + NewID()
	for range 2 {
		tx, err := store.beginORM(ctx)
		if err != nil {
			t.Fatal(err)
		}
		calls := 0
		apply := func() error { calls++; return nil }
		changed, err := syncSeed(ctx, tx, source, []byte("v1"), apply)
		if err != nil || !changed || calls != 1 {
			tx.Rollback()
			t.Fatalf("expected initial sync after rollback, changed=%v err=%v", changed, err)
		}
		changed, err = syncSeed(ctx, tx, source, []byte("v1"), apply)
		tx.Rollback()
		if err != nil || changed || calls != 1 {
			t.Fatalf("expected same data to be skipped, changed=%v err=%v", changed, err)
		}
	}
}
