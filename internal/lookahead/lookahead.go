// Package lookahead decides which pages to prepare, keeps the finished ones
// within a byte budget, and hands the display only the page it last asked for.
//
// It knows nothing about images or GTK: a page is an opaque key and an opaque
// value, and the caller supplies how to load one, how big it is, and how to run
// something on the display thread. That keeps the ordering, eviction and
// cancellation rules testable without a display, like internal/layout and
// internal/control.
package lookahead

import (
	"context"
	"errors"
	"sync"
)

// ErrSuperseded is what Show reports when a later Show replaced the request
// before its page was drawn.
var ErrSuperseded = errors.New("superseded by a later page turn")

// Config is what a Pages needs from its owner. Every field is required.
type Config[K comparable, V any] struct {
	// Load prepares one page. It runs on its own goroutine and should return
	// soon after ctx is cancelled. At most two run at once, counting cancelled
	// ones that have not returned yet.
	Load func(ctx context.Context, k K) (V, error)
	// Size is what a finished page counts against Budget, in bytes.
	Size func(V) int64
	// Budget is a hard limit on the sum of Size over every cached page.
	Budget int64
	// Post runs a function later on the display thread. At most one posted
	// function is outstanding at a time.
	Post func(func())
	// Reclaim frees the memory of values that are no longer referenced. It is
	// never called on the caller's goroutine.
	Reclaim func()
	// PreloadFailed is told about a failed preload.
	PreloadFailed func(K, error)
}

// Pages is a small cache of prepared pages plus the loads in progress.
//
// Everything is ordered by plan: the page being shown, then the pages worth
// having ready, most wanted first. A page outside the plan is neither kept nor
// loaded, so the plan bounds the cache and the budget caps it.
type Pages[K comparable, V any] struct {
	cfg Config[K, V]

	mu     sync.Mutex
	plan   []K
	cached map[K]entry[V]
	used   int64
	jobs   map[K]*job
	// skip holds pages not to preload again under this plan: the load failed, or
	// the page did not fit. The next plan clears it, so a failure is never
	// remembered for longer than one page turn, and Show ignores it.
	skip map[K]bool
	// want is the page the display is waiting for, nil once it is delivered.
	want   *request[K, V]
	posted bool

	// One load at a time in each. Two separate slots, because a cancelled load can
	// take a moment to stop: a preload that is winding down must not hold up the
	// page the operator is waiting for, and a held key must not pile up
	// half-finished pages in memory.
	foreground, background chan struct{}
}

type entry[V any] struct {
	v    V
	size int64
}

type job struct{ cancel context.CancelFunc }

type request[K comparable, V any] struct {
	key   K
	done  func(V, error)
	ready bool // loaded or failed; waiting for the display thread
	v     V
	err   error
}

// New returns an empty Pages.
func New[K comparable, V any](cfg Config[K, V]) *Pages[K, V] {
	return &Pages[K, V]{
		cfg:        cfg,
		cached:     map[K]entry[V]{},
		jobs:       map[K]*job{},
		skip:       map[K]bool{},
		foreground: make(chan struct{}, 1),
		background: make(chan struct{}, 1),
	}
}

// Show asks for page k, and for the pages in ahead to be prepared after it, most
// wanted first. It must be called on the display thread and never blocks.
//
// done is called exactly once, on the display thread: before Show returns if the
// page is ready, otherwise through Post. A request that is still waiting when
// Show is called again gets ErrSuperseded, whatever state its load was in; done
// must not call Show in answer to that.
//
// A load of k that is already running, preload or not, is joined rather than
// repeated. If k is not ready, every other load is cancelled so that nothing
// competes with it.
func (p *Pages[K, V]) Show(k K, ahead []K, done func(V, error)) {
	p.mu.Lock()
	old := p.want
	p.want = nil

	var v V
	hit := false
	if e, ok := p.cached[k]; ok {
		v, hit = e.v, true
	} else if old != nil && old.key == k && old.ready && old.err == nil {
		// Finished but not yet delivered, and too big to have been cached.
		v, hit = old.v, true
	}

	dropped := p.replanLocked(append([]K{k}, ahead...))
	if hit {
		if _, ok := p.cached[k]; !ok {
			p.skip[k] = true // it did not fit a moment ago either
		}
	} else {
		p.want = &request[K, V]{key: k, done: done}
		for key, j := range p.jobs {
			if key != k {
				p.cancelLocked(key, j)
			}
		}
		if p.jobs[k] == nil {
			p.startLocked(k, p.foreground)
		}
	}
	p.preloadLocked()
	p.mu.Unlock()

	if dropped {
		go p.cfg.Reclaim()
	}
	if old != nil {
		var none V
		old.done(none, ErrSuperseded)
	}
	if hit {
		done(v, nil)
	}
}

// Preload replaces what is worth preparing without asking for anything to be
// shown. A page the display is waiting for stays first.
func (p *Pages[K, V]) Preload(keys []K) {
	p.mu.Lock()
	if p.want != nil {
		keys = append([]K{p.want.key}, keys...)
	}
	dropped := p.replanLocked(keys)
	p.preloadLocked()
	p.mu.Unlock()
	if dropped {
		go p.cfg.Reclaim()
	}
}

// Waiting reports whether the display is still waiting for a page. It exists so a
// test can tell "nothing was asked for" from "not loaded yet".
func (p *Pages[K, V]) Waiting() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.want != nil
}

// Flush forgets every prepared page and every preload in progress, for when the
// images behind the keys may have changed. A page being waited for is left alone.
func (p *Pages[K, V]) Flush() {
	p.mu.Lock()
	for key, j := range p.jobs {
		if p.want == nil || p.want.key != key {
			p.cancelLocked(key, j)
		}
	}
	dropped := len(p.cached) > 0
	clear(p.cached)
	p.used = 0
	p.plan = nil
	p.mu.Unlock()
	if dropped {
		go p.cfg.Reclaim()
	}
}

// replanLocked installs a plan, dropping cached pages and loads outside it. It
// reports whether any cached page was dropped.
func (p *Pages[K, V]) replanLocked(plan []K) (dropped bool) {
	p.plan = plan
	clear(p.skip)
	for key := range p.cached {
		if p.rankLocked(key) < 0 {
			p.evictLocked(key)
			dropped = true
		}
	}
	for key, j := range p.jobs {
		if p.rankLocked(key) < 0 {
			p.cancelLocked(key, j)
		}
	}
	return dropped
}

// rankLocked is k's place in the plan, 0 being the most wanted, or -1.
func (p *Pages[K, V]) rankLocked(k K) int {
	for i, key := range p.plan {
		if key == k {
			return i
		}
	}
	return -1
}

func (p *Pages[K, V]) evictLocked(k K) {
	p.used -= p.cached[k].size
	delete(p.cached, k)
}

// cancelLocked abandons a load. It is forgotten at once, so a later request for
// the same page starts afresh instead of joining a load that is giving up.
func (p *Pages[K, V]) cancelLocked(k K, j *job) {
	j.cancel()
	delete(p.jobs, k)
}

// preloadLocked starts the most wanted preload that is still needed, unless the
// display is waiting for a page or a load is already running.
func (p *Pages[K, V]) preloadLocked() {
	if (p.want != nil && !p.want.ready) || len(p.jobs) > 0 {
		return
	}
	for _, k := range p.plan {
		if _, ok := p.cached[k]; !ok && !p.skip[k] {
			p.startLocked(k, p.background)
			return
		}
	}
}

func (p *Pages[K, V]) startLocked(k K, slot chan struct{}) {
	ctx, cancel := context.WithCancel(context.Background())
	j := &job{cancel: cancel}
	p.jobs[k] = j
	go func() {
		defer cancel()
		select {
		case slot <- struct{}{}:
		case <-ctx.Done():
			return // cancelled, so already forgotten
		}
		// Both may have been ready, and select picks either.
		if ctx.Err() == nil {
			v, err := p.cfg.Load(ctx, k)
			p.finish(k, j, v, err)
		}
		// Before the slot is given back, so the next load does not start on top of
		// this one's leftovers.
		p.cfg.Reclaim()
		<-slot
	}()
}

// finish takes in a load that has ended.
func (p *Pages[K, V]) finish(k K, j *job, v V, err error) {
	p.mu.Lock()
	if p.jobs[k] != j {
		p.mu.Unlock()
		return // cancelled while it ran
	}
	delete(p.jobs, k)
	if err != nil || !p.storeLocked(k, v) {
		p.skip[k] = true
	}
	wanted := p.want != nil && p.want.key == k
	post := false
	if wanted {
		p.want.ready, p.want.v, p.want.err = true, v, err
		post = !p.posted
		p.posted = true
	}
	p.preloadLocked()
	p.mu.Unlock()

	if post {
		p.cfg.Post(p.deliver)
	}
	if err != nil && !wanted {
		p.cfg.PreloadFailed(k, err)
	}
}

// storeLocked caches a page, evicting less wanted ones to make room, and reports
// whether it fits. The cache never exceeds the budget, not even briefly.
func (p *Pages[K, V]) storeLocked(k K, v V) bool {
	rank := p.rankLocked(k)
	if rank < 0 {
		return false
	}
	size := p.cfg.Size(v)
	var lesser int64
	for key, e := range p.cached {
		if p.rankLocked(key) > rank {
			lesser += e.size
		}
	}
	if p.used-lesser+size > p.cfg.Budget {
		return false
	}
	for i := len(p.plan) - 1; p.used+size > p.cfg.Budget; i-- {
		victim := p.plan[i]
		// By rank, not by i: a short gallery puts the same page in the plan twice.
		if _, ok := p.cached[victim]; ok && p.rankLocked(victim) > rank {
			p.evictLocked(victim)
			p.skip[victim] = true // there is no room for it under this plan
		}
	}
	p.cached[k] = entry[V]{v: v, size: size}
	p.used += size
	return true
}

// deliver hands over the awaited page, on the display thread. It looks up what is
// wanted NOW, so a page passed since it was posted is not drawn.
func (p *Pages[K, V]) deliver() {
	p.mu.Lock()
	p.posted = false
	w := p.want
	if w == nil || !w.ready {
		p.mu.Unlock()
		return
	}
	p.want = nil
	p.mu.Unlock()
	w.done(w.v, w.err)
}
