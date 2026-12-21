package store

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestSitemapKindsCoverEveryFamilyOnce(t *testing.T) {
	kinds := (&Store{}).SitemapKinds()
	if !sort.StringsAreSorted(kinds) || len(kinds) != len(sitemapQueries)+len(sitemapKeyedKinds) {
		t.Fatalf("kinds: %v", kinds)
	}
	for kind := range sitemapKeyedKinds {
		if _, both := sitemapQueries[kind]; both {
			t.Fatalf("%s is defined as both a sorted and a keyed family", kind)
		}
	}
	// The score index is far too large to sort, so it must stay keyed.
	if _, keyed := sitemapKeyedKinds["osu-public-scores"]; !keyed {
		t.Fatal("osu-public-scores must be listed by key range")
	}
}

func TestSitemapBoundTokensRoundTripAndRejectGarbage(t *testing.T) {
	token := encodeSitemapBound([]string{"profiles", `Example "Player"`, "benchmarks"})
	lower, upper, err := decodeSortedSitemapBounds(token, "")
	if err != nil || upper != nil || len(lower) != 3 || lower[1] != `Example "Player"` {
		t.Fatalf("sorted bound: %v %v %v", lower, upper, err)
	}
	if _, _, err := decodeSortedSitemapBounds("not json", ""); err == nil {
		t.Fatal("malformed sorted bound accepted")
	}
	if _, _, err := decodeSortedSitemapBounds("", "[]"); err == nil {
		t.Fatal("empty sorted bound accepted")
	}

	from, to, err := decodeKeyedSitemapBounds("", "42")
	if err != nil || from != nil || to == nil || *to != 42 {
		t.Fatalf("keyed bound: %v %v %v", from, to, err)
	}
	if _, _, err := decodeKeyedSitemapBounds("1; DROP TABLE x", ""); err == nil {
		t.Fatal("malformed keyed bound accepted")
	}
}

func TestSitemapSamplePercentTargetsShardSize(t *testing.T) {
	for size, want := range map[int]string{5000: "1.0000", 50000: "0.1000", 10: "100.0000"} {
		if got := sitemapSamplePercent(size); got != want {
			t.Fatalf("shard size %d: sample %s%%, want %s%%", size, got, want)
		}
	}
}

func sitemapTestStore(t *testing.T) (*Store, *pgxpool.Pool) {
	t.Helper()
	dsn := os.Getenv("AIMMOD_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("AIMMOD_TEST_DATABASE_URL is required for PostgreSQL integration test")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	schema := fmt.Sprintf("sitemap_test_%d", time.Now().UnixNano())
	if _, err = pool.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") })
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	isolated, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(isolated.Close)
	for _, sql := range []string{schemaSQL, hubUserIdentityViewSQL} {
		if _, err = isolated.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	return &Store{pool: isolated}, isolated
}

// listEveryShard walks a family the way a crawler does and fails if any entry
// is missing, repeated or out of order across shards.
func listEveryShard(t *testing.T, s *Store, kind string, shardSize, wantEntries int) []string {
	t.Helper()
	ctx := context.Background()
	shards, err := s.SitemapShards(ctx, kind, shardSize)
	if err != nil {
		t.Fatal(err)
	}
	if len(shards) == 0 || shards[0] != "" {
		t.Fatalf("%s: first shard must be open below: %v", kind, shards)
	}
	seen := map[string]bool{}
	for i, from := range shards {
		to := ""
		if i+1 < len(shards) {
			to = shards[i+1]
		}
		paths, err := s.SitemapPaths(ctx, kind, from, to, 50000)
		if err != nil {
			t.Fatal(err)
		}
		if len(paths) == 0 {
			t.Fatalf("%s: shard %d of %d is empty", kind, i+1, len(shards))
		}
		for _, path := range paths {
			if seen[path] {
				t.Fatalf("%s: %s is in two shards", kind, path)
			}
			seen[path] = true
		}
	}
	if len(seen) != wantEntries {
		t.Fatalf("%s: shards list %d entries, want %d", kind, len(seen), wantEntries)
	}
	return shards
}

func TestSitemapSortedFamilyShardsCoverEveryEntryOnce(t *testing.T) {
	s, pool := sitemapTestStore(t)
	ctx := context.Background()
	// Names with spaces, quotes and mixed case exercise the collation and the
	// bound tokens. Blank ids are filtered by the family's own query.
	if _, err := pool.Exec(ctx, `
INSERT INTO kovaaks_user_cache (steam_id, kovaaks_username)
SELECT CASE WHEN i % 3 = 0 THEN 'Steam ' || i WHEN i % 3 = 1 THEN 'steam"' || i ELSE 'STEAM-' || i END, 'user-' || i FROM generate_series(1, 137) i;
INSERT INTO kovaaks_user_cache (steam_id, kovaaks_username) VALUES ('  ', 'blank');`); err != nil {
		t.Fatal(err)
	}

	shards := listEveryShard(t, s, "external-profiles", 25, 137)
	if len(shards) != 6 {
		t.Fatalf("137 entries in shards of 25 must plan 6 shards, got %d", len(shards))
	}
	paths, err := s.SitemapPaths(ctx, "external-profiles", shards[1], shards[2], 50000)
	if err != nil || len(paths) != 25 {
		t.Fatalf("inner shard holds %d entries, want 25: %v", len(paths), err)
	}
	if !strings.HasPrefix(paths[0], "/u/") || strings.ContainsAny(paths[0], ` "`) {
		t.Fatalf("path not escaped: %s", paths[0])
	}

	// A row added after planning falls into an existing shard.
	if _, err := pool.Exec(ctx, `INSERT INTO kovaaks_user_cache (steam_id, kovaaks_username) VALUES ('zzz-late', 'late'), ('!early', 'early')`); err != nil {
		t.Fatal(err)
	}
	last, err := s.SitemapPaths(ctx, "external-profiles", shards[len(shards)-1], "", 50000)
	if err != nil || last[len(last)-1] != "/u/zzz-late" {
		t.Fatalf("late row missing from the last shard: %v %v", last, err)
	}
	first, err := s.SitemapPaths(ctx, "external-profiles", "", shards[1], 50000)
	if err != nil || first[0] != "/u/%21early" {
		t.Fatalf("early row missing from the first shard: %v %v", first, err)
	}
}

func TestSitemapKeyedFamilyShardsCoverEveryEntryOnce(t *testing.T) {
	s, pool := sitemapTestStore(t)
	ctx := context.Background()
	if shards, err := s.SitemapShards(ctx, "osu-public-scores", 100); err != nil || len(shards) != 0 {
		t.Fatalf("an empty family must have no shards: %v %v", shards, err)
	}

	// Sparse, uneven ids: dense recent scores and a thin tail of old ones.
	const rows = 20000
	if _, err := pool.Exec(ctx, `
INSERT INTO osu_public_score_index (score_id, osu_user_id, ruleset, played_at, has_replay, item)
SELECT CASE WHEN i <= 2000 THEN i * 100000 ELSE 5000000000 + i * 7 END, 1, 'osu', NOW(), false, jsonb_build_object('filler', repeat('x', 600))
FROM generate_series(1, $1) i`, rows); err != nil {
		t.Fatal(err)
	}

	shards := listEveryShard(t, s, "osu-public-scores", 100, rows)
	if len(shards) < rows/100/2 || len(shards) > rows/100*2 {
		t.Fatalf("%d rows in shards of about 100 planned %d shards", rows, len(shards))
	}
	largest := 0
	for i, from := range shards {
		to := ""
		if i+1 < len(shards) {
			to = shards[i+1]
		}
		paths, err := s.SitemapPaths(ctx, "osu-public-scores", from, to, 50000)
		if err != nil {
			t.Fatal(err)
		}
		if len(paths) > largest {
			largest = len(paths)
		}
	}
	if largest > 1000 {
		t.Fatalf("largest shard holds %d entries for a target of 100", largest)
	}

	again, err := s.SitemapShards(ctx, "osu-public-scores", 100)
	if err != nil || strings.Join(again, ",") != strings.Join(shards, ",") {
		t.Fatal("planning an unchanged table must give the same shards")
	}
	paths, err := s.SitemapPaths(ctx, "osu-public-scores", "", shards[1], 3)
	if err != nil || len(paths) != 3 || paths[0] != "/osu/scores/100000" {
		t.Fatalf("first shard: %v %v", paths, err)
	}
}

func TestSitemapQueriesAreCancelledByTheServer(t *testing.T) {
	s, _ := sitemapTestStore(t)
	started := time.Now()
	err := s.sitemapRead(context.Background(), 200*time.Millisecond, func(tx pgx.Tx) error {
		_, err := tx.Exec(context.Background(), `SELECT pg_sleep(30)`)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "statement timeout") {
		t.Fatalf("query was not cancelled by the server: %v", err)
	}
	if time.Since(started) > 10*time.Second {
		t.Fatalf("cancellation took %s", time.Since(started))
	}
}

func TestSitemapEveryFamilyPlansAndLists(t *testing.T) {
	s, _ := sitemapTestStore(t)
	ctx := context.Background()
	for _, kind := range s.SitemapKinds() {
		shards, err := s.SitemapShards(ctx, kind, 5000)
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		if len(shards) != 0 {
			t.Fatalf("%s: empty database planned %d shards", kind, len(shards))
		}
		if _, err := s.SitemapPaths(ctx, kind, "", "", 50000); err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
	}
	if _, err := s.SitemapShards(ctx, "private", 5000); err == nil {
		t.Fatal("unknown family planned")
	}
	if _, err := s.SitemapPaths(ctx, "private", "", "", 10); err == nil {
		t.Fatal("unknown family listed")
	}
}
