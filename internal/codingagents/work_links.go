package codingagents

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// WorkLinkProjectsTTL is how long a successful project list is cached.
	WorkLinkProjectsTTL = time.Hour

	workLinkRetryAfterFailure = time.Minute
	workLinkHTTPTimeout       = 5 * time.Second
)

// WorkLinkFetchFunc GETs rawURL with bearer token and returns the 2xx body.
type WorkLinkFetchFunc func(rawURL, bearerToken string) (string, error)

// WorkLinkProjects caches platform project slugs asynchronously so launches
// never block or fail on the projects service.
type WorkLinkProjects struct {
	domain      string
	bearerToken func() string
	fetch       WorkLinkFetchFunc
	now         func() time.Time

	inFlight   atomic.Bool
	mu         sync.RWMutex
	cached     []string
	byID       map[string]string
	refreshDue time.Time
}

// NewWorkLinkProjects constructs a WorkLinkProjects cache for domain.
func NewWorkLinkProjects(domain string, bearerToken func() string) *WorkLinkProjects {
	return NewWorkLinkProjectsWithFetch(domain, bearerToken, defaultWorkLinkFetch, time.Now)
}

// NewWorkLinkProjectsWithFetch constructs a WorkLinkProjects with custom fetch and clock (for tests).
func NewWorkLinkProjectsWithFetch(
	domain string,
	bearerToken func() string,
	fetch WorkLinkFetchFunc,
	now func() time.Time,
) *WorkLinkProjects {
	if now == nil {
		now = time.Now
	}
	if fetch == nil {
		fetch = defaultWorkLinkFetch
	}
	return &WorkLinkProjects{
		domain:      strings.TrimSpace(domain),
		bearerToken: bearerToken,
		fetch:       fetch,
		now:         now,
	}
}

// Start kicks off the initial background refresh and returns p.
func (p *WorkLinkProjects) Start() *WorkLinkProjects {
	_ = p.Slugs()
	return p
}

// Slugs returns the cached sorted distinct project slugs without blocking.
// Starts an asynchronous refresh if empty or past TTL.
func (p *WorkLinkProjects) Slugs() []string {
	if p.domain == "" {
		return nil
	}
	p.mu.RLock()
	due := p.refreshDue
	cached := slices.Clone(p.cached)
	p.mu.RUnlock()

	if (due.IsZero() || !p.now().Before(due)) && p.inFlight.CompareAndSwap(false, true) {
		go p.refresh()
	}
	return cached
}

// Slug is the slug of the project with this id, or empty while it is not known. It does not block.
func (p *WorkLinkProjects) Slug(projectID string) string {
	_ = p.Slugs()
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.byID[projectID]
}

func (p *WorkLinkProjects) refresh() {
	defer p.inFlight.Store(false)
	token := ""
	if p.bearerToken != nil {
		token = strings.TrimSpace(p.bearerToken())
	}
	if token == "" {
		p.mu.Lock()
		p.refreshDue = p.now().Add(workLinkRetryAfterFailure)
		p.mu.Unlock()
		return
	}
	url := "https://projects.qits." + p.domain + "/projects/api/projects"
	body, err := p.fetch(url, token)
	if err != nil {
		p.mu.Lock()
		p.refreshDue = p.now().Add(workLinkRetryAfterFailure)
		p.mu.Unlock()
		return
	}
	slugs, byID, err := parseProjects(body)
	if err != nil {
		p.mu.Lock()
		p.refreshDue = p.now().Add(workLinkRetryAfterFailure)
		p.mu.Unlock()
		return
	}
	p.mu.Lock()
	p.cached = slugs
	p.byID = byID
	p.refreshDue = p.now().Add(WorkLinkProjectsTTL)
	p.mu.Unlock()
}

// ParseWorkLinkProjects extracts sorted, distinct non-blank entries[].project.slug values.
func ParseWorkLinkProjects(body string) ([]string, error) {
	slugs, _, err := parseProjects(body)
	return slugs, err
}

// parseProjects also answers the slugs by project id.
func parseProjects(body string) ([]string, map[string]string, error) {
	var parsed struct {
		Entries []struct {
			Project *struct {
				ID   string `json:"id"`
				Slug string `json:"slug"`
			} `json:"project"`
		} `json:"entries"`
	}
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		return nil, nil, err
	}
	seen, byID := make(map[string]struct{}, len(parsed.Entries)), map[string]string{}
	var out []string
	for _, entry := range parsed.Entries {
		if entry.Project == nil {
			continue
		}
		slug := strings.TrimSpace(entry.Project.Slug)
		if slug == "" {
			continue
		}
		if entry.Project.ID != "" {
			byID[entry.Project.ID] = slug
		}
		if _, dup := seen[slug]; dup {
			continue
		}
		seen[slug] = struct{}{}
		out = append(out, slug)
	}
	sort.Strings(out)
	return out, byID, nil
}

func defaultWorkLinkFetch(rawURL, bearerToken string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), workLinkHTTPTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+bearerToken)
	req.Header.Set("Accept", "application/json")
	client := &http.Client{Timeout: workLinkHTTPTimeout}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("GET %s answered %d", rawURL, resp.StatusCode)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	return string(data), nil
}
