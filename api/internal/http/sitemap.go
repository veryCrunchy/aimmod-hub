package httpserver

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Small shards stay comfortably below both Google's 50,000 URL and 50MB limits.
const sitemapPageSize = 5000

// A shard can outgrow its planned size before the next plan. This is the
// protocol's ceiling for one file.
const sitemapMaxURLs = 50000
const sitemapNamespace = "http://www.sitemaps.org/schemas/sitemap/0.9"

const (
	// How long a shard plan is served before it is rebuilt in the background.
	sitemapPlanTTL = time.Hour
	// How long a failed plan is left alone before the next attempt.
	sitemapPlanRetry = time.Minute
	// A plan outlives the request that started it, so the next one finds it.
	sitemapPlanTimeout = 90 * time.Second
	// Shard listings allowed at once. Crawlers fetch shards in bursts, and
	// each listing holds a database connection.
	sitemapConcurrentPages = 4
)

type sitemapStore interface {
	SitemapKinds() []string
	SitemapShards(ctx context.Context, kind string, shardSize int) ([]string, error)
	SitemapPaths(ctx context.Context, kind, from, to string, limit int) ([]string, error)
}

// sitemapPlanner remembers how each family is cut into shards. Planning is the
// expensive part of a sitemap, so requests never plan concurrently: one
// background build runs at a time, and everyone else gets the last plan.
type sitemapPlanner struct {
	store sitemapStore
	now   func() time.Time

	mu    sync.Mutex
	plans map[string]*sitemapPlan
	slot  chan struct{}
}

type sitemapPlan struct {
	shards   []string
	ready    bool
	expires  time.Time
	retryAt  time.Time
	err      error
	building chan struct{}
}

func newSitemapPlanner(st sitemapStore) *sitemapPlanner {
	return &sitemapPlanner{store: st, now: time.Now, plans: map[string]*sitemapPlan{}, slot: make(chan struct{}, 1)}
}

// shards returns the lower bound of every shard of a family. A stale plan is
// returned at once while it is rebuilt; only a missing plan makes the caller wait.
func (p *sitemapPlanner) shards(ctx context.Context, kind string) ([]string, error) {
	p.mu.Lock()
	plan := p.plans[kind]
	if plan == nil {
		plan = &sitemapPlan{}
		p.plans[kind] = plan
	}
	now := p.now()
	if plan.building == nil && now.After(plan.expires) && !now.Before(plan.retryAt) {
		plan.building = make(chan struct{})
		go p.build(kind, plan)
	}
	if plan.ready {
		shards := plan.shards
		p.mu.Unlock()
		return shards, nil
	}
	building, err := plan.building, plan.err
	p.mu.Unlock()
	if building == nil {
		return nil, err
	}
	select {
	case <-building:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if plan.ready {
		return plan.shards, nil
	}
	return nil, plan.err
}

func (p *sitemapPlanner) build(kind string, plan *sitemapPlan) {
	p.slot <- struct{}{}
	ctx, cancel := context.WithTimeout(context.Background(), sitemapPlanTimeout)
	shards, err := p.store.SitemapShards(ctx, kind, sitemapPageSize)
	cancel()
	<-p.slot

	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	if err != nil {
		log.Printf("sitemap: could not plan %s shards: %v", kind, err)
		plan.err = err
		plan.retryAt = now.Add(sitemapPlanRetry)
	} else {
		plan.shards, plan.ready, plan.err = shards, true, nil
		plan.expires = now.Add(sitemapPlanTTL)
	}
	close(plan.building)
	plan.building = nil
}

type sitemapIndex struct {
	XMLName  xml.Name     `xml:"sitemapindex"`
	Xmlns    string       `xml:"xmlns,attr"`
	Sitemaps []sitemapURL `xml:"sitemap"`
}

func newSitemapHandler(origin string, st sitemapStore) http.Handler {
	origin = strings.TrimRight(strings.TrimSpace(origin), "/")
	if origin == "" {
		origin = "https://aimmod.app"
	}
	static := newStaticSitemapHandler(origin)
	var kinds []string
	known := map[string]bool{}
	if st != nil {
		kinds = st.SitemapKinds()
		for _, kind := range kinds {
			known[kind] = true
		}
	}
	planner := newSitemapPlanner(st)
	pages := make(chan struct{}, sitemapConcurrentPages)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Path == "/sitemaps/pages.xml" {
			static.ServeHTTP(w, r)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		unavailable := func() {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Retry-After", "60")
			http.Error(w, "sitemap temporarily unavailable", http.StatusServiceUnavailable)
		}
		if st == nil {
			unavailable()
			return
		}
		if r.URL.Path == "/sitemap.xml" {
			index := sitemapIndex{Xmlns: sitemapNamespace, Sitemaps: []sitemapURL{{Loc: origin + "/sitemaps/pages.xml"}}}
			planned, failed := 0, 0
			for _, kind := range kinds {
				shards, err := planner.shards(ctx, kind)
				if err != nil {
					failed++
					continue
				}
				planned++
				if len(shards) > 49999-len(index.Sitemaps) {
					unavailable()
					return
				}
				for page := range shards {
					index.Sitemaps = append(index.Sitemaps, sitemapURL{Loc: fmt.Sprintf("%s/sitemaps/%s-%d.xml", origin, kind, page+1)})
				}
			}
			if failed > 0 && planned == 0 {
				unavailable()
				return
			}
			// One family failing must not hide the others, but the gap should
			// not be cached as if it were the whole index.
			writeSitemap(w, r, index, failed == 0)
			return
		}
		name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/sitemaps/"), ".xml")
		split := strings.LastIndex(name, "-")
		if split < 1 || !strings.HasSuffix(r.URL.Path, ".xml") {
			http.NotFound(w, r)
			return
		}
		kind, rawPage := name[:split], name[split+1:]
		page, err := strconv.Atoi(rawPage)
		if err != nil || page < 1 || page > 50000 || strconv.Itoa(page) != rawPage {
			http.NotFound(w, r)
			return
		}
		if !known[kind] {
			http.NotFound(w, r)
			return
		}
		shards, err := planner.shards(ctx, kind)
		if err != nil {
			unavailable()
			return
		}
		if page > len(shards) {
			http.NotFound(w, r)
			return
		}
		from, to := shards[page-1], ""
		if page < len(shards) {
			to = shards[page]
		}
		select {
		case pages <- struct{}{}:
		case <-ctx.Done():
			unavailable()
			return
		}
		paths, err := st.SitemapPaths(ctx, kind, from, to, sitemapMaxURLs)
		<-pages
		if err != nil {
			unavailable()
			return
		}
		if len(paths) == 0 {
			http.NotFound(w, r)
			return
		}
		set := sitemapURLSet{Xmlns: sitemapNamespace}
		seen := map[string]bool{}
		for _, path := range paths {
			u, err := url.Parse(path)
			if err != nil || u.IsAbs() || u.Host != "" || !strings.HasPrefix(path, "/") || u.RawQuery != "" || u.Fragment != "" || seen[path] {
				continue
			}
			seen[path] = true
			set.URLs = append(set.URLs, sitemapURL{Loc: origin + path})
		}
		writeSitemap(w, r, set, true)
	})
}

func writeSitemap(w http.ResponseWriter, r *http.Request, document any, complete bool) {
	var body bytes.Buffer
	body.WriteString(xml.Header)
	if err := xml.NewEncoder(&body).Encode(document); err != nil || body.Len() > 50*1024*1024 {
		http.Error(w, "could not build sitemap", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	if complete {
		w.Header().Set("Cache-Control", "public, max-age=300, must-revalidate")
	} else {
		w.Header().Set("Cache-Control", "no-store")
	}
	if r.Method != http.MethodHead {
		_, _ = w.Write(body.Bytes())
	}
}
