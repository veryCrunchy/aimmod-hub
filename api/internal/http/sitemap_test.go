package httpserver

import (
	"context"
	"encoding/xml"
	"errors"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeSitemapStore struct {
	mu       sync.Mutex
	shards   map[string][]string
	shardErr map[string]error
	paths    []string
	err      error
	// When set, a call waits here before it returns.
	planGate, pageGate chan struct{}

	kind, from, to string
	limit          int
	plans          map[string]int
	listing, peak  int
}

func (s *fakeSitemapStore) SitemapKinds() []string {
	kinds := []string{"profiles", "runs", "osu-replays", "osu-profiles"}
	sort.Strings(kinds)
	return kinds
}

func (s *fakeSitemapStore) SitemapShards(_ context.Context, kind string, _ int) ([]string, error) {
	s.mu.Lock()
	if s.plans == nil {
		s.plans = map[string]int{}
	}
	s.plans[kind]++
	gate := s.planGate
	s.mu.Unlock()
	if gate != nil {
		<-gate
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return nil, s.err
	}
	if err := s.shardErr[kind]; err != nil {
		return nil, err
	}
	return s.shards[kind], nil
}

func (s *fakeSitemapStore) SitemapPaths(_ context.Context, kind, from, to string, limit int) ([]string, error) {
	s.mu.Lock()
	s.kind, s.from, s.to, s.limit = kind, from, to, limit
	s.listing++
	if s.listing > s.peak {
		s.peak = s.listing
	}
	gate := s.pageGate
	s.mu.Unlock()
	if gate != nil {
		<-gate
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listing--
	return s.paths, s.err
}

func (s *fakeSitemapStore) planned(kind string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.plans[kind]
}

func TestSitemapIndexPaginatesAllPublicFamilies(t *testing.T) {
	s := &fakeSitemapStore{shards: map[string][]string{"profiles": {"", "m"}, "runs": {"", "k"}, "osu-replays": {""}}}
	r := httptest.NewRecorder()
	newSitemapHandler("https://example.com/", s).ServeHTTP(r, httptest.NewRequest("GET", "/sitemap.xml", nil))
	var index sitemapIndex
	if err := xml.Unmarshal(r.Body.Bytes(), &index); err != nil {
		t.Fatal(err)
	}
	if r.Code != 200 || index.Xmlns != sitemapNamespace || len(index.Sitemaps) != 6 {
		t.Fatalf("invalid index: %d %+v", r.Code, index)
	}
	for i, want := range []string{"pages.xml", "osu-replays-1.xml", "profiles-1.xml", "profiles-2.xml", "runs-1.xml", "runs-2.xml"} {
		if index.Sitemaps[i].Loc != "https://example.com/sitemaps/"+want {
			t.Fatal(index.Sitemaps[i])
		}
	}
	if !strings.Contains(r.Header().Get("Cache-Control"), "max-age") {
		t.Fatal("complete index must be cacheable")
	}
}

func TestSitemapIndexKeepsHealthyFamiliesWhenOneCannotBePlanned(t *testing.T) {
	s := &fakeSitemapStore{
		shards:   map[string][]string{"profiles": {""}, "runs": {""}},
		shardErr: map[string]error{"runs": errors.New("query cancelled")},
	}
	r := httptest.NewRecorder()
	newSitemapHandler("https://example.com", s).ServeHTTP(r, httptest.NewRequest("GET", "/sitemap.xml", nil))
	body := r.Body.String()
	if r.Code != 200 || !strings.Contains(body, "/sitemaps/profiles-1.xml") || strings.Contains(body, "/sitemaps/runs-") {
		t.Fatalf("partial index: %d %s", r.Code, body)
	}
	if r.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("an incomplete index must not be cached")
	}
}

func TestSitemapShardEncodingRangeAndDeduplication(t *testing.T) {
	s := &fakeSitemapStore{
		shards: map[string][]string{"profiles": {"", "first", "second"}},
		paths:  []string{"/profiles/Example%20Player%26Co", "/profiles/Example%20Player%26Co", "//other.example/path", "/search?q=test"},
	}
	h := newSitemapHandler("https://example.com", s)
	r := httptest.NewRecorder()
	h.ServeHTTP(r, httptest.NewRequest("GET", "/sitemaps/profiles-2.xml", nil))
	var set sitemapURLSet
	if err := xml.Unmarshal(r.Body.Bytes(), &set); err != nil {
		t.Fatal(err)
	}
	if s.kind != "profiles" || s.from != "first" || s.to != "second" || s.limit != sitemapMaxURLs || len(set.URLs) != 1 || set.URLs[0].Loc != "https://example.com/profiles/Example%20Player%26Co" {
		t.Fatalf("bad shard: %q..%q limit %d %+v", s.from, s.to, s.limit, set)
	}
	if set.URLs[0].LastMod != "" {
		t.Fatal("invented modification date")
	}

	// The outer shards stay open so rows added after planning are still listed.
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/sitemaps/profiles-1.xml", nil))
	if s.from != "" || s.to != "first" {
		t.Fatalf("first shard range: %q..%q", s.from, s.to)
	}
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/sitemaps/profiles-3.xml", nil))
	if s.from != "second" || s.to != "" {
		t.Fatalf("last shard range: %q..%q", s.from, s.to)
	}
}

func TestSitemapErrorsAreNotCachedAsEmptySuccess(t *testing.T) {
	for _, path := range []string{"/sitemap.xml", "/sitemaps/profiles-1.xml"} {
		r := httptest.NewRecorder()
		newSitemapHandler("", &fakeSitemapStore{err: errors.New("database offline")}).ServeHTTP(r, httptest.NewRequest("GET", path, nil))
		if r.Code != 503 || r.Header().Get("Cache-Control") != "no-store" || r.Header().Get("Retry-After") == "" {
			t.Fatal(path, r)
		}
	}
}

func TestSitemapRejectsInvalidAndEmptyShards(t *testing.T) {
	planned := map[string][]string{"runs": {"", "k"}}
	for _, path := range []string{"/sitemaps/private-1.xml", "/sitemaps/profiles-0.xml", "/sitemaps/profiles-01.xml", "/sitemaps/profiles-50001.xml", "/sitemaps/profiles-1.xml/extra", "/sitemaps/profiles-1.xml", "/sitemaps/runs-3.xml", "/sitemaps/runs-1.xml"} {
		r := httptest.NewRecorder()
		newSitemapHandler("", &fakeSitemapStore{shards: planned}).ServeHTTP(r, httptest.NewRequest("GET", path, nil))
		if r.Code != 404 {
			t.Fatalf("%s: %d", path, r.Code)
		}
	}
}

func TestSitemapShardRequestsShareOnePlan(t *testing.T) {
	gate := make(chan struct{})
	s := &fakeSitemapStore{shards: map[string][]string{"runs": {"", "k"}}, paths: []string{"/runs/example"}, planGate: gate}
	h := newSitemapHandler("https://example.com", s)

	const requests = 25
	codes := make(chan int, requests)
	for i := 0; i < requests; i++ {
		go func() {
			r := httptest.NewRecorder()
			h.ServeHTTP(r, httptest.NewRequest("GET", "/sitemaps/runs-1.xml", nil))
			codes <- r.Code
		}()
	}
	waitFor(t, func() bool { return s.planned("runs") == 1 })
	close(gate)
	for i := 0; i < requests; i++ {
		if code := <-codes; code != 200 {
			t.Fatalf("request %d: %d", i, code)
		}
	}
	if got := s.planned("runs"); got != 1 {
		t.Fatalf("planned %d times for one burst", got)
	}
}

func TestSitemapLimitsConcurrentShardListings(t *testing.T) {
	gate := make(chan struct{})
	s := &fakeSitemapStore{shards: map[string][]string{"runs": {""}}, paths: []string{"/runs/example"}, pageGate: gate}
	h := newSitemapHandler("https://example.com", s)

	const requests = sitemapConcurrentPages * 3
	var done sync.WaitGroup
	for i := 0; i < requests; i++ {
		done.Add(1)
		go func() {
			defer done.Done()
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/sitemaps/runs-1.xml", nil))
		}()
	}
	waitFor(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.listing == sitemapConcurrentPages
	})
	close(gate)
	done.Wait()
	if s.peak > sitemapConcurrentPages {
		t.Fatalf("%d listings ran at once, limit is %d", s.peak, sitemapConcurrentPages)
	}
}

func TestSitemapPlannerServesTheOldPlanWhileItRebuilds(t *testing.T) {
	s := &fakeSitemapStore{shards: map[string][]string{"runs": {""}}}
	p := newSitemapPlanner(s)
	clock := time.Unix(1_700_000_000, 0)
	var clockMu sync.Mutex
	p.now = func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return clock }
	advance := func(d time.Duration) { clockMu.Lock(); clock = clock.Add(d); clockMu.Unlock() }

	if shards, err := p.shards(context.Background(), "runs"); err != nil || len(shards) != 1 {
		t.Fatalf("first plan: %v %v", shards, err)
	}
	if _, _ = p.shards(context.Background(), "runs"); s.planned("runs") != 1 {
		t.Fatal("a fresh plan was rebuilt")
	}

	gate := make(chan struct{})
	s.mu.Lock()
	s.planGate = gate
	s.shards = map[string][]string{"runs": {"", "k"}}
	s.mu.Unlock()
	advance(sitemapPlanTTL + time.Second)
	if shards, err := p.shards(context.Background(), "runs"); err != nil || len(shards) != 1 {
		t.Fatalf("stale plan was not served during the rebuild: %v %v", shards, err)
	}
	waitFor(t, func() bool { return s.planned("runs") == 2 })
	close(gate)
	waitFor(t, func() bool {
		shards, _ := p.shards(context.Background(), "runs")
		return len(shards) == 2
	})
}

func TestSitemapPlannerKeepsTheLastPlanAndBacksOffAfterAFailure(t *testing.T) {
	s := &fakeSitemapStore{shards: map[string][]string{"runs": {""}}}
	p := newSitemapPlanner(s)
	clock := time.Unix(1_700_000_000, 0)
	var clockMu sync.Mutex
	p.now = func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return clock }
	advance := func(d time.Duration) { clockMu.Lock(); clock = clock.Add(d); clockMu.Unlock() }

	if _, err := p.shards(context.Background(), "runs"); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.err = errors.New("statement timeout")
	s.mu.Unlock()
	advance(sitemapPlanTTL + time.Second)
	if shards, err := p.shards(context.Background(), "runs"); err != nil || len(shards) != 1 {
		t.Fatalf("last plan lost: %v %v", shards, err)
	}
	waitFor(t, func() bool { return s.planned("runs") == 2 })
	waitFor(t, func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.plans["runs"].building == nil
	})

	// Requests inside the back-off window must not start another build.
	for i := 0; i < 10; i++ {
		if shards, err := p.shards(context.Background(), "runs"); err != nil || len(shards) != 1 {
			t.Fatalf("last plan lost: %v %v", shards, err)
		}
	}
	if got := s.planned("runs"); got != 2 {
		t.Fatalf("planned %d times inside the back-off window", got)
	}
	advance(sitemapPlanRetry + time.Second)
	_, _ = p.shards(context.Background(), "runs")
	waitFor(t, func() bool { return s.planned("runs") == 3 })
}

func TestSitemapPlannerBuildOutlivesTheRequestThatStartedIt(t *testing.T) {
	gate := make(chan struct{})
	s := &fakeSitemapStore{shards: map[string][]string{"runs": {""}}, planGate: gate}
	p := newSitemapPlanner(s)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := p.shards(ctx, "runs"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiter ignored its deadline: %v", err)
	}
	close(gate)
	waitFor(t, func() bool {
		shards, err := p.shards(context.Background(), "runs")
		return err == nil && len(shards) == 1
	})
	if got := s.planned("runs"); got != 1 {
		t.Fatalf("the abandoned build was repeated: %d", got)
	}
}

func waitFor(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestSitemapMethodsAndStaticFallback(t *testing.T) {
	h := newSitemapHandler("https://example.com", &fakeSitemapStore{})
	for _, path := range []string{"/sitemap.xml", "/sitemaps/pages.xml"} {
		r := httptest.NewRecorder()
		h.ServeHTTP(r, httptest.NewRequest("POST", path, nil))
		if r.Code != 405 {
			t.Fatal(r.Code)
		}
	}
	r := httptest.NewRecorder()
	h.ServeHTTP(r, httptest.NewRequest("HEAD", "/sitemap.xml", nil))
	if r.Code != 200 || r.Body.Len() != 0 {
		t.Fatal(r)
	}
	r = httptest.NewRecorder()
	newSitemapHandler("https://example.com", nil).ServeHTTP(r, httptest.NewRequest("GET", "/sitemaps/pages.xml", nil))
	if r.Code != 200 || !strings.Contains(r.Body.String(), "https://example.com/osu/learn/") {
		t.Fatal(r)
	}
	r = httptest.NewRecorder()
	h.ServeHTTP(r, httptest.NewRequest("HEAD", "/sitemaps/pages.xml", nil))
	if r.Code != 200 || r.Body.Len() != 0 {
		t.Fatal(r)
	}
}

func TestPlayerHandlesWithDotsArePages(t *testing.T) {
	for _, route := range []string{"profiles/example.player", "profiles/example.player/benchmarks", "osu/profiles/example.player", "u/kovaaks/example.player"} {
		if isStaticAssetPath(route) {
			t.Fatalf("profile served as missing asset: %s", route)
		}
	}
	h := staticTestHandler(t)
	r := httptest.NewRecorder()
	h.ServeHTTP(r, httptest.NewRequest("GET", "/u/kovaaks/Example%20Player?filter=x", nil))
	if !strings.Contains(r.Body.String(), `href="https://aimmod.app/u/kovaaks/Example%20Player"`) {
		t.Fatal("canonical lost path escaping or retained query")
	}
	r = httptest.NewRecorder()
	h.ServeHTTP(r, httptest.NewRequest("GET", "/not-a-real-page", nil))
	if r.Code != 404 || r.Header().Get("X-Robots-Tag") != "noindex, nofollow" {
		t.Fatal("unknown route is a soft 404")
	}
}

func TestProfileRouteBoundariesAndUnavailableDetails(t *testing.T) {
	for _, path := range []string{"/profiles/example", "/profiles/example/benchmarks", "/profiles/example/benchmarks/123", "/profiles/example/scenarios/example-map", "/scenarios/example-map/", "/runs/example-run"} {
		meta := resolvePageMeta(context.Background(), path, "https://example.com"+path, nil)
		if !meta.NoIndex {
			t.Fatalf("unavailable data indexed: %s", path)
		}
	}
	for _, path := range []string{"/profiles/example/invalid", "/profiles/example/benchmarks/0", "/profiles/example/scenarios/map/extra"} {
		if reProfile.MatchString(path) {
			t.Fatalf("unknown profile page matched: %s", path)
		}
	}
}
