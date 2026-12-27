package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"trace.invalid/trace/internal/social"
	"trace.invalid/trace/internal/storage"
	"trace.invalid/trace/internal/subscription"
)

// Manually entered links are authoritative. Each derived snapshot belongs
// to one source on one subscription and is never written back into Links.
type profileSnapshot struct {
	URLs    []string
	Attempt time.Time
	Failure string
	pending bool
}

type profileStore struct {
	mu      sync.Mutex
	path    string
	records map[string]map[string]*profileSnapshot
	wake    chan struct{}
	client  *http.Client
}

func openProfileStore(dir string) *profileStore {
	p := &profileStore{path: filepath.Join(dir, "social-profiles-v1.json"), wake: make(chan struct{}, 1), client: profileHTTP}
	data, err := os.ReadFile(p.path)
	if err == nil {
		if json.Unmarshal(data, &p.records) != nil {
			return nil
		}
	} else if !os.IsNotExist(err) {
		return nil
	}
	if p.records == nil {
		p.records = make(map[string]map[string]*profileSnapshot)
	}
	return p
}

func (p *profileStore) decorate(sub *subscription.Subscription) {
	if len(sub.Links) == 0 {
		return
	}
	if p != nil {
		p.mu.Lock()
		defer p.mu.Unlock()
	}
	seen := map[string]bool{}
	add := func(raw string) {
		name, url := social.Profile(raw)
		if url != "" && !seen[url] {
			seen[url] = true
			sub.Profiles = append(sub.Profiles, subscription.CustomLink{Label: name, URL: url})
		}
	}
	for _, link := range sub.Links {
		source := social.Source(link.URL)
		if source == "" {
			add(link.URL)
			continue
		}
		sub.HasProfileSource = true
		if p == nil {
			sub.ProfileStatus = "同步记录不可用"
			continue
		}
		record := p.records[sub.ID][source]
		if record == nil {
			if sub.ProfileStatus == "" {
				sub.ProfileStatus = "待同步"
			}
			continue
		}
		for _, address := range record.URLs {
			add(address)
		}
		if record.pending {
			sub.ProfileStatus = "同步中…"
		} else if record.Failure != "" {
			sub.ProfileStatus = record.Failure
			if len(record.URLs) > 0 {
				sub.ProfileStatus += "，保留上次结果"
			}
		}
	}
}

// Saving local links or explicitly requesting sync enrolls sources.
// Merely importing or browsing a subscription never sends a request.
func (p *profileStore) configure(sub subscription.Subscription, force bool) error {
	if p == nil {
		return errors.New("同步记录不可用")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	previous := p.records[sub.ID]
	queued := false
	next := map[string]*profileSnapshot{}
	for _, link := range sub.Links {
		source := social.Source(link.URL)
		if source == "" {
			continue
		}
		record := previous[source]
		if record == nil {
			record = &profileSnapshot{pending: true}
		} else if force && !record.pending && time.Since(record.Attempt) >= time.Minute {
			copy := *record
			copy.pending = true
			record = &copy
		}
		queued = queued || record.pending
		next[source] = record
	}
	if force && !queued {
		return errors.New("刚刚同步过，请稍后再试")
	}
	if len(next) == 0 && len(previous) == 0 {
		return nil
	}
	if len(next) == 0 {
		delete(p.records, sub.ID)
	} else {
		p.records[sub.ID] = next
	}
	if err := storage.WriteJSONAtomic(p.path, p.records, 0600); err != nil {
		p.records[sub.ID] = previous
		return errors.New("无法保存社交主页同步记录")
	}
	select {
	case p.wake <- struct{}{}:
	default:
	}
	return nil
}

func (b *Backend) RefreshSubscriptionLinks(id string) error {
	return b.changeLinks(func() error {
		sub, ok, err := b.subs.Lookup(id)
		if err != nil || !ok || sub.ID != id {
			return errors.New("找不到这个订阅")
		}
		return b.profiles.configure(sub, true)
	})
}

func (b *Backend) AddSubscriptionLink(id, raw string) error {
	_, err := b.AppendSubscriptionLink(id, subscription.CustomLink{URL: raw})
	return err
}

type profileJob struct {
	id, source string
	snapshot   *profileSnapshot
}

func (p *profileStore) due(now time.Time) []profileJob {
	p.mu.Lock()
	defer p.mu.Unlock()
	var jobs []profileJob
	for id, sources := range p.records {
		for source, record := range sources {
			if record == nil || social.Source(source) != source {
				continue
			}
			if record.pending || (record.Failure != "站点限制访问" && now.Sub(record.Attempt) >= 24*time.Hour) {
				record.pending = true
				jobs = append(jobs, profileJob{id, source, record})
			}
		}
	}
	return jobs
}

func (p *profileStore) finish(job profileJob, urls []string, failure string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	current := p.records[job.id][job.source]
	// Removal or replacement invalidates any in-flight request, including
	// when the same address is added again before a stale response returns.
	if current != job.snapshot {
		return
	}
	next := profileSnapshot{Attempt: time.Now().UTC(), URLs: current.URLs, Failure: failure}
	if failure == "" && len(urls) > 0 {
		next.URLs = urls
	}
	p.records[job.id][job.source] = &next
	if err := storage.WriteJSONAtomic(p.path, p.records, 0600); err != nil {
		next.URLs = current.URLs
		next.Failure = "保存同步结果失败"
	}
}

func (b *Backend) runProfileSync(ctx context.Context) {
	p := b.profiles
	tick := time.NewTicker(time.Hour)
	defer tick.Stop()
	for {
		if b.HasAnyLogin() {
			for _, job := range p.due(time.Now()) {
				if ctx.Err() != nil {
					return
				}
				sub, ok, err := b.subs.Lookup(job.id)
				if err != nil {
					continue
				}
				if !ok || sub.ID != job.id || !slices.ContainsFunc(sub.Links, func(l subscription.CustomLink) bool { return social.Source(l.URL) == job.source }) {
					p.mu.Lock()
					if p.records[job.id][job.source] == job.snapshot {
						delete(p.records[job.id], job.source)
						_ = storage.WriteJSONAtomic(p.path, p.records, 0600)
					}
					p.mu.Unlock()
					continue
				}
				urls, failure := fetchProfile(ctx, job.source, p.client)
				if ctx.Err() != nil {
					return
				}
				p.finish(job, urls, failure)
				b.events.Publish(EventSubscriptionChecked, "links_updated")
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Second):
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-p.wake:
		}
	}
}
