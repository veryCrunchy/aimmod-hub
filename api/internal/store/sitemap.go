package store

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Sitemap queries use the same public records as the page APIs. Each row is a
// list of path segments, escaped only after querying so names remain intact.
// No replay files, private scores or unlisted share links are published here.
const scenarioSitemapSlug = `trim(both '-' from regexp_replace(regexp_replace(lower(trim(sr.scenario_name)), '[^a-z0-9 _''.-]', '', 'g'), '[- _''.]+', '-', 'g'))`

var sitemapQueries = map[string]string{
	"profiles":            `SELECT ARRAY['profiles', hui.user_handle] AS segments FROM hub_user_identity hui WHERE trim(hui.user_handle) <> ''`,
	"runs":                `SELECT ARRAY['runs', COALESCE(NULLIF(public_run_id, ''), session_id)] AS segments FROM scenario_runs`,
	"scenarios":           `SELECT DISTINCT ARRAY['scenarios', ` + scenarioSitemapSlug + `] AS segments FROM scenario_runs sr WHERE ` + scenarioSitemapSlug + ` <> ''`,
	"player-scenarios":    `SELECT DISTINCT ARRAY['profiles', hui.user_handle, 'scenarios', ` + scenarioSitemapSlug + `] AS segments FROM scenario_runs sr JOIN hub_user_identity hui ON hui.user_id = sr.user_id WHERE trim(hui.user_handle) <> '' AND ` + scenarioSitemapSlug + ` <> ''`,
	"profile-benchmarks":  `SELECT ARRAY['profiles', hui.user_handle, 'benchmarks'] AS segments FROM hub_user_identity hui WHERE trim(hui.user_handle) <> '' AND EXISTS (SELECT 1 FROM linked_accounts a WHERE a.user_id = hui.user_id AND a.provider = 'steam' AND trim(a.provider_account_id) <> '')`,
	"osu-profiles":        `SELECT ARRAY['osu', 'profiles', hui.user_handle] AS segments FROM hub_user_identity hui JOIN osu_profiles p ON p.user_id = hui.user_id WHERE trim(hui.user_handle) <> '' AND EXISTS (SELECT 1 FROM osu_scores s WHERE s.user_id = hui.user_id AND s.visibility = 'public')`,
	"osu-public-players":  `SELECT DISTINCT ARRAY['osu','profiles',osu_user_id::text] AS segments FROM osu_public_players WHERE updated_at>NOW()-INTERVAL '30 days'`,
	"osu-replays":         `SELECT ARRAY['osu', 'replays', s.share_id] AS segments FROM osu_scores s JOIN osu_profiles p ON p.user_id = s.user_id JOIN osu_beatmap_difficulties d ON d.difficulty_key = s.difficulty_key JOIN osu_beatmap_sets b ON b.set_key = d.set_key WHERE s.visibility = 'public'`,
	"external-profiles":   `SELECT ARRAY['u', steam_id] AS segments FROM kovaaks_user_cache WHERE trim(steam_id) <> ''`,
	"osu-scores":          `SELECT DISTINCT ARRAY['osu', 'scores', online_score_id::text] AS segments FROM osu_scores WHERE visibility = 'public' AND online_score_id > 0`,
	"benchmarks":          `SELECT DISTINCT ARRAY['benchmarks', benchmark_id::text] AS segments FROM sitemap_benchmarks`,
	"player-benchmarks":   `SELECT DISTINCT ARRAY['profiles', hui.user_handle, 'benchmarks', b.benchmark_id::text] AS segments FROM hub_user_identity hui JOIN linked_accounts steam ON steam.user_id = hui.user_id AND steam.provider = 'steam' LEFT JOIN linked_accounts k ON k.user_id = hui.user_id AND k.provider = 'kovaaks' JOIN sitemap_benchmarks b ON b.username = lower(COALESCE(NULLIF(trim(k.username), ''), NULLIF(trim(k.display_name), ''), k.provider_account_id, '')) WHERE trim(steam.provider_account_id) <> '' AND trim(hui.user_handle) <> ''`,
	"external-benchmarks": `SELECT DISTINCT ARRAY['u', c.steam_id, 'benchmarks', b.benchmark_id::text] AS segments FROM kovaaks_user_cache c JOIN sitemap_benchmarks b ON b.username = lower(trim(c.kovaaks_username)) WHERE trim(c.steam_id) <> ''`,
	"kovaaks-profiles":    `SELECT DISTINCT ARRAY['u', 'kovaaks', b.username] AS segments FROM sitemap_benchmarks b WHERE NOT EXISTS (SELECT 1 FROM kovaaks_user_cache c WHERE lower(trim(c.kovaaks_username)) = b.username AND trim(c.steam_id) <> '')`,
}

// Tables too large to sort for a sitemap. Their shards are ranges of an
// indexed BIGINT key, and the range boundaries come from a block sample, so
// neither listing a shard nor planning the shards reads the whole table.
type sitemapKeyedKind struct {
	table, key, segments string
}

var sitemapKeyedKinds = map[string]sitemapKeyedKind{
	"osu-public-scores": {table: "osu_public_score_index", key: "score_id", segments: `ARRAY['osu','scores',score_id::text]`},
}

// Sampled rows between two shard boundaries. More samples make shard sizes
// more even; fewer make planning cheaper.
const sitemapSamplesPerShard = 50

// The server enforces these limits itself. A request that times out only
// drops its connection, and PostgreSQL would otherwise finish the query anyway.
const (
	sitemapPageTimeout  = 10 * time.Second
	sitemapShardTimeout = 60 * time.Second
)

// Replace only after a successful provider response. Failed requests leave the
// last known public catalog available for discovery.
func (s *Store) SaveSitemapBenchmarks(ctx context.Context, username string, ids []uint32) error {
	username = strings.ToLower(strings.TrimSpace(username))
	if username == "" {
		return nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// Serialize replacement for the same public player if provider requests race.
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, username); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `DELETE FROM sitemap_benchmarks WHERE username = $1`, username); err != nil {
		return err
	}
	values := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id > 0 {
			values = append(values, int64(id))
		}
	}
	if _, err = tx.Exec(ctx, `INSERT INTO sitemap_benchmarks (username, benchmark_id) SELECT $1, id FROM unnest($2::bigint[]) AS id ON CONFLICT DO NOTHING`, username, values); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// SitemapKinds lists every sitemap family in a stable order.
func (s *Store) SitemapKinds() []string {
	kinds := make([]string, 0, len(sitemapQueries)+len(sitemapKeyedKinds))
	for kind := range sitemapQueries {
		kinds = append(kinds, kind)
	}
	for kind := range sitemapKeyedKinds {
		kinds = append(kinds, kind)
	}
	sort.Strings(kinds)
	return kinds
}

// SitemapShards plans the shards of one family. It returns the lower bound of
// each shard as an opaque token. The first shard is unbounded below and the
// last unbounded above, so rows added after planning still land in a shard.
// A family without entries has no shards.
func (s *Store) SitemapShards(ctx context.Context, kind string, shardSize int) ([]string, error) {
	if shardSize < 1 {
		return nil, fmt.Errorf("invalid sitemap shard size")
	}
	var bounds []string
	err := s.sitemapRead(ctx, sitemapShardTimeout, func(tx pgx.Tx) error {
		var err error
		if keyed, ok := sitemapKeyedKinds[kind]; ok {
			bounds, err = sampledSitemapBounds(ctx, tx, keyed, shardSize)
		} else if query, ok := sitemapQueries[kind]; ok {
			bounds, err = sortedSitemapBounds(ctx, tx, query, shardSize)
		} else {
			err = fmt.Errorf("unknown sitemap kind")
		}
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("plan sitemap %s: %w", kind, err)
	}
	return bounds, nil
}

func sortedSitemapBounds(ctx context.Context, tx pgx.Tx, query string, shardSize int) ([]string, error) {
	// Sorting a whole family spills to disk with the default work_mem.
	if _, err := tx.Exec(ctx, `SELECT set_config('work_mem', '64MB', true)`); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT segments FROM (SELECT segments, row_number() OVER (ORDER BY segments COLLATE "C") AS position FROM (`+query+`) entries) numbered WHERE (position - 1) % $1 = 0 ORDER BY position`, shardSize)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var bounds []string
	for rows.Next() {
		var segments []string
		if err := rows.Scan(&segments); err != nil {
			return nil, err
		}
		bounds = append(bounds, encodeSitemapBound(segments))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(bounds) > 0 {
		bounds[0] = ""
	}
	return bounds, nil
}

func sampledSitemapBounds(ctx context.Context, tx pgx.Tx, kind sitemapKeyedKind, shardSize int) ([]string, error) {
	var populated bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+kind.table+`)`).Scan(&populated); err != nil {
		return nil, err
	}
	if !populated {
		return nil, nil
	}
	// A fixed seed keeps the boundaries stable while the table is unchanged.
	rows, err := tx.Query(ctx, `SELECT `+kind.key+` FROM (SELECT `+kind.key+`, row_number() OVER (ORDER BY `+kind.key+`) AS position FROM `+kind.table+` TABLESAMPLE SYSTEM (`+sitemapSamplePercent(shardSize)+`) REPEATABLE (1)) sampled WHERE position % $1 = 0 ORDER BY `+kind.key, sitemapSamplesPerShard)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	bounds := []string{""}
	for rows.Next() {
		var key int64
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		bounds = append(bounds, strconv.FormatInt(key, 10))
	}
	return bounds, rows.Err()
}

// sitemapSamplePercent is the share of the table to sample so that about
// sitemapSamplesPerShard sampled rows fall into a shard of the wanted size.
func sitemapSamplePercent(shardSize int) string {
	percent := 100 * float64(sitemapSamplesPerShard) / float64(shardSize)
	if percent > 100 {
		percent = 100
	}
	return strconv.FormatFloat(percent, 'f', 4, 64)
}

// SitemapPaths lists one shard: the entries from the lower bound up to, but
// not including, the upper bound. An empty bound leaves that side open.
func (s *Store) SitemapPaths(ctx context.Context, kind, from, to string, limit int) ([]string, error) {
	if limit < 1 || limit > 50000 {
		return nil, fmt.Errorf("invalid sitemap page")
	}
	var paths []string
	err := s.sitemapRead(ctx, sitemapPageTimeout, func(tx pgx.Tx) error {
		var rows pgx.Rows
		var err error
		if keyed, ok := sitemapKeyedKinds[kind]; ok {
			lower, upper, boundErr := decodeKeyedSitemapBounds(from, to)
			if boundErr != nil {
				return boundErr
			}
			rows, err = tx.Query(ctx, `SELECT `+keyed.segments+` FROM `+keyed.table+` WHERE ($1::bigint IS NULL OR `+keyed.key+` >= $1) AND ($2::bigint IS NULL OR `+keyed.key+` < $2) ORDER BY `+keyed.key+` LIMIT $3`, lower, upper, limit)
		} else if query, ok := sitemapQueries[kind]; ok {
			lower, upper, boundErr := decodeSortedSitemapBounds(from, to)
			if boundErr != nil {
				return boundErr
			}
			rows, err = tx.Query(ctx, `SELECT segments FROM (`+query+`) entries WHERE ($1::text[] IS NULL OR segments COLLATE "C" >= $1::text[]) AND ($2::text[] IS NULL OR segments COLLATE "C" < $2::text[]) ORDER BY segments COLLATE "C" LIMIT $3`, lower, upper, limit)
		} else {
			return fmt.Errorf("unknown sitemap kind")
		}
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var segments []string
			if err := rows.Scan(&segments); err != nil {
				return err
			}
			for i, segment := range segments {
				segments[i] = url.PathEscape(segment)
			}
			paths = append(paths, "/"+strings.Join(segments, "/"))
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("list sitemap %s: %w", kind, err)
	}
	return paths, nil
}

func encodeSitemapBound(segments []string) string {
	token, _ := json.Marshal(segments)
	return string(token)
}

func decodeSortedSitemapBounds(from, to string) (lower, upper []string, err error) {
	decode := func(token string) ([]string, error) {
		if token == "" {
			return nil, nil
		}
		var segments []string
		if err := json.Unmarshal([]byte(token), &segments); err != nil || len(segments) == 0 {
			return nil, fmt.Errorf("invalid sitemap bound")
		}
		return segments, nil
	}
	if lower, err = decode(from); err != nil {
		return nil, nil, err
	}
	upper, err = decode(to)
	return lower, upper, err
}

func decodeKeyedSitemapBounds(from, to string) (lower, upper *int64, err error) {
	decode := func(token string) (*int64, error) {
		if token == "" {
			return nil, nil
		}
		key, err := strconv.ParseInt(token, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid sitemap bound")
		}
		return &key, nil
	}
	if lower, err = decode(from); err != nil {
		return nil, nil, err
	}
	upper, err = decode(to)
	return lower, upper, err
}

// sitemapRead runs fn in a read-only transaction that PostgreSQL cancels by
// itself once the timeout passes.
func (s *Store) sitemapRead(ctx context.Context, timeout time.Duration, fn func(pgx.Tx) error) error {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT set_config('statement_timeout', $1, true)`, strconv.FormatInt(timeout.Milliseconds(), 10)); err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
