// Copyright 2026 The Agent Substrate Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package workercache maintains an in-memory view of all workers, kept current
// via store.Interface.WatchWorkers. Reads use a lock-free atomic snapshot with
// by-node and (sandbox class, labels) group indices so scheduling can iterate
// matching workers without copying the fleet or blocking on watch updates.
package workercache

import (
	"context"
	"fmt"
	"iter"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.ate.dev/substrate/api/ateapi/v1"
	"go.ate.dev/substrate/cmd/ateapi/internal/store"
	"go.ate.dev/substrate/internal/hardware"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/wait"
)

const (
	// relistPageSize is the page size used for the relist.
	relistPageSize = 1000

	// relistJitterFactor spreads periodic relists across [1.0, 1.0+factor] of
	// relistInterval so multiple ate-api-server replicas started together do not
	// stampede PostgreSQL with synchronized full-table ListWorkers scans.
	relistJitterFactor = 0.2

	// maxEventBatch caps how many already-buffered watch events watchEvents
	// drains into a single applyBatch call so bursts trigger one snapshot
	// rebuild instead of one per event.
	maxEventBatch = 128
)

// workerEntry holds the latest version of one worker along with the immutable
// structural attributes it is indexed under. Status and allocation updates swap
// worker atomically without rebuilding the fleet snapshot; any structural
// change allocates a new workerEntry so readers on older snapshots see a
// consistent node, sandbox class, and label set.
type workerEntry struct {
	worker       atomic.Pointer[ateapi.Worker]
	node         string
	sandboxClass string
	labels       labels.Set
	groupKey     string
}

func newWorkerEntry(w *ateapi.Worker) *workerEntry {
	class := hardware.SandboxClass(w.GetStatus())
	lbls := w.GetLabels()
	e := &workerEntry{
		node:         w.GetNodeName(),
		sandboxClass: class,
		labels:       labels.Set(lbls),
		groupKey:     workerGroupKey(class, lbls),
	}
	e.worker.Store(w)
	return e
}

func workerGroupKey(sandboxClass string, lbls map[string]string) string {
	if len(lbls) == 0 {
		return "0:" + sandboxClass
	}
	var keyBuf [8]string
	keys := keyBuf[:0]
	for k := range lbls {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	// Prefix with label count and length-prefix each field so arbitrary
	// characters cannot collide across sandboxClass, keys, or values.
	size := len(sandboxClass) + 16
	for _, k := range keys {
		size += len(k) + len(lbls[k]) + 16
	}
	var b strings.Builder
	b.Grow(size)
	var numBuf [20]byte
	b.Write(strconv.AppendInt(numBuf[:0], int64(len(keys)), 10))
	b.WriteByte(':')
	writeLenPrefixed(&b, sandboxClass)
	for _, k := range keys {
		writeLenPrefixed(&b, k)
		writeLenPrefixed(&b, lbls[k])
	}
	return b.String()
}

func writeLenPrefixed(b *strings.Builder, s string) {
	var numBuf [20]byte
	b.Write(strconv.AppendInt(numBuf[:0], int64(len(s)), 10))
	b.WriteByte(':')
	b.WriteString(s)
}

// workerGroup collects all entries sharing the same sandbox class and label
// set so unpinned Matching calls evaluate selectors once per pool profile
// rather than once per worker.
type workerGroup struct {
	sandboxClass string
	labels       labels.Set
	entries      []*workerEntry
}

// workerSnapshot is an immutable view of the fleet membership and indices,
// replaced only on relist or when workers are added, deleted, or change node,
// sandbox class, or labels.
type workerSnapshot struct {
	all    []*workerEntry
	byName map[string]*workerEntry
	byNode map[string][]*workerEntry
	groups []*workerGroup
}

func buildSnapshot(entries map[string]*workerEntry, prev *workerSnapshot) *workerSnapshot {
	n := len(entries)
	all := make([]*workerEntry, 0, n)
	byName := make(map[string]*workerEntry, n)

	nodeHint := 0
	groupHint := 0
	if prev != nil {
		nodeHint = len(prev.byNode)
		groupHint = len(prev.groups)
	}
	nodeCounts := make(map[string]int, nodeHint)
	groupCounts := make(map[string]int, groupHint)
	for key, e := range entries {
		all = append(all, e)
		byName[key] = e
		nodeCounts[e.node]++
		groupCounts[e.groupKey]++
	}

	// Carve all per-node and per-group slices from two flat backing arrays
	// with 3-index slicing so rebuilds do O(1) slice allocations regardless of
	// node count.
	nodeBacking := make([]*workerEntry, n)
	byNode := make(map[string][]*workerEntry, len(nodeCounts))
	nodeOff := 0
	for node, count := range nodeCounts {
		byNode[node] = nodeBacking[nodeOff : nodeOff : nodeOff+count]
		nodeOff += count
	}

	groupBacking := make([]*workerEntry, n)
	groupSlice := make([]workerGroup, len(groupCounts))
	groups := make([]*workerGroup, 0, len(groupCounts))
	groupByKey := make(map[string]*workerGroup, len(groupCounts))
	groupOff := 0
	for _, e := range all {
		byNode[e.node] = append(byNode[e.node], e)
		g, ok := groupByKey[e.groupKey]
		if !ok {
			count := groupCounts[e.groupKey]
			g = &groupSlice[len(groups)]
			g.sandboxClass = e.sandboxClass
			g.labels = e.labels
			g.entries = groupBacking[groupOff : groupOff : groupOff+count]
			groupOff += count
			groupByKey[e.groupKey] = g
			groups = append(groups, g)
		}
		g.entries = append(g.entries, e)
	}

	return &workerSnapshot{
		all:    all,
		byName: byName,
		byNode: byNode,
		groups: groups,
	}
}

// Cache maintains an in-memory snapshot of all workers.
//
// TODO: add metrics — at minimum a gauge for worker count, a counter for
// resync events, and a counter for failed worker-watch notifications.
type Cache struct {
	store          workerListWatcher
	relistInterval time.Duration

	snap  atomic.Pointer[workerSnapshot]
	ready atomic.Bool

	// mu serializes writers (applyBatch, relist, Forget, AddHandler).
	// Readers never acquire mu; they read lock-free from snap.
	mu       sync.Mutex
	entries  map[string]*workerEntry
	handlers []func(*ateapi.Worker)
}

// AddHandler registers handler to be called with every Worker the cache holds
// now, every Worker a watch event creates or updates, and every Worker a relist
// finds new or at a different version, so a change a missed event carried
// still reaches it. It runs on the goroutine applying the change and must not
// block.
func (c *Cache) AddHandler(handler func(*ateapi.Worker)) {
	c.mu.Lock()
	c.handlers = append(c.handlers, handler)
	current := make([]*ateapi.Worker, 0, len(c.entries))
	for _, e := range c.entries {
		current = append(current, e.worker.Load())
	}
	c.mu.Unlock()
	for _, w := range current {
		handler(w)
	}
}

// notify calls handlers with each of workers.
func notify(handlers []func(*ateapi.Worker), workers ...*ateapi.Worker) {
	for _, h := range handlers {
		for _, w := range workers {
			h(w)
		}
	}
}

// New creates a Cache backed by a given store. relistInterval must be positive
// and controls how often the cache performs a full ListWorkers to recover from
// state drifts caused by missing WorkerWatch events (jittered up to +20% to
// avoid synchronized relists across replicas).
func New(store workerListWatcher, relistInterval time.Duration) *Cache {
	if relistInterval <= 0 {
		panic(fmt.Sprintf("workercache: relistInterval must be positive, got %v", relistInterval))
	}
	return &Cache{
		store:          store,
		relistInterval: relistInterval,
		entries:        make(map[string]*workerEntry),
	}
}

// workerListWatcher enumerates the exact storage methods needed by this
// package and nothing more.
type workerListWatcher interface {
	WatchWorkers(ctx context.Context) (*store.WorkerWatch, error)
	ListWorkers(ctx context.Context, opts store.ListOptions) (store.ListResponse[*ateapi.Worker], error)
}

// Start syncs the cache synchronously, then spawns a background goroutine
// that streams updates, relists periodically, and resyncs on connection loss.
// Returns as soon as the initial sync succeeds.
func (c *Cache) Start(ctx context.Context) error {
	watch, err := c.sync(ctx)
	if err != nil {
		return err
	}
	c.ready.Store(true)
	go c.watchEvents(ctx, watch)
	return nil
}

// Filter selects cached workers matching every set field.
type Filter struct {
	// Nodes, when non-empty, restricts iteration to workers running on one of
	// these nodes.
	Nodes []string

	// SandboxClass, when non-empty, restricts iteration to workers reporting
	// this sandbox class.
	SandboxClass string

	// TemplateSelector and ActorSelector, when non-nil and non-empty, must both
	// match the worker's labels.
	TemplateSelector labels.Selector
	ActorSelector    labels.Selector
}

func normalizeFilter(f Filter) (Filter, bool) {
	if f.TemplateSelector != nil && f.TemplateSelector.Empty() {
		f.TemplateSelector = nil
	}
	if f.ActorSelector != nil && f.ActorSelector.Empty() {
		f.ActorSelector = nil
	}
	hasAttr := f.SandboxClass != "" || f.TemplateSelector != nil || f.ActorSelector != nil
	return f, hasAttr
}

func (f Filter) matchesClassAndLabels(sandboxClass string, lbls labels.Set) bool {
	if f.SandboxClass != "" && sandboxClass != f.SandboxClass {
		return false
	}
	if f.TemplateSelector != nil && !f.TemplateSelector.Matches(lbls) {
		return false
	}
	if f.ActorSelector != nil && !f.ActorSelector.Matches(lbls) {
		return false
	}
	return true
}

// Matches reports whether w satisfies every field set on f.
func (f Filter) Matches(w *ateapi.Worker) bool {
	if len(f.Nodes) > 0 && !slices.Contains(f.Nodes, w.GetNodeName()) {
		return false
	}
	return f.matchesClassAndLabels(hardware.SandboxClass(w.GetStatus()), labels.Set(w.GetLabels()))
}

func (c *Cache) snapshot() (*workerSnapshot, error) {
	if !c.ready.Load() {
		return nil, fmt.Errorf("worker cache not ready")
	}
	return c.snap.Load(), nil
}

// Matching returns an exact, reusable iterator over cached workers satisfying
// filter. It reads from a lock-free snapshot without copying the fleet; yielded
// workers must not be modified by the caller. Returns an error if the cache is
// not ready (brief window during reconnect); callers are expected to retry.
func (c *Cache) Matching(filter Filter) (iter.Seq[*ateapi.Worker], error) {
	snap, err := c.snapshot()
	if err != nil {
		return nil, err
	}
	filter, hasAttrFilter := normalizeFilter(filter)
	nodes := filter.Nodes
	if len(nodes) == 0 {
		if !hasAttrFilter {
			return func(yield func(*ateapi.Worker) bool) {
				for _, e := range snap.all {
					if !yield(e.worker.Load()) {
						return
					}
				}
			}, nil
		}
		return func(yield func(*ateapi.Worker) bool) {
			for _, g := range snap.groups {
				if !filter.matchesClassAndLabels(g.sandboxClass, g.labels) {
					continue
				}
				for _, e := range g.entries {
					if !yield(e.worker.Load()) {
						return
					}
				}
			}
		}, nil
	}
	if len(nodes) == 1 {
		entries := snap.byNode[nodes[0]]
		return func(yield func(*ateapi.Worker) bool) {
			for _, e := range entries {
				if hasAttrFilter && !filter.matchesClassAndLabels(e.sandboxClass, e.labels) {
					continue
				}
				if !yield(e.worker.Load()) {
					return
				}
			}
		}, nil
	}
	nodeSlices := make([][]*workerEntry, 0, len(nodes))
	for i, node := range nodes {
		if i > 0 && slices.Contains(nodes[:i], node) {
			continue
		}
		if entries := snap.byNode[node]; len(entries) > 0 {
			nodeSlices = append(nodeSlices, entries)
		}
	}
	return func(yield func(*ateapi.Worker) bool) {
		for _, entries := range nodeSlices {
			for _, e := range entries {
				if hasAttrFilter && !filter.matchesClassAndLabels(e.sandboxClass, e.labels) {
					continue
				}
				if !yield(e.worker.Load()) {
					return
				}
			}
		}
	}, nil
}

// Workers returns a snapshot of all currently known workers. The returned
// slice and its elements must not be modified by the caller. Returns an error
// if the cache is not ready (brief window during reconnect); callers are
// expected to retry.
func (c *Cache) Workers() ([]*ateapi.Worker, error) {
	snap, err := c.snapshot()
	if err != nil {
		return nil, err
	}
	out := make([]*ateapi.Worker, len(snap.all))
	for i, e := range snap.all {
		out[i] = e.worker.Load()
	}
	return out, nil
}

// Worker returns the worker with the given name. The returned worker must not
// be modified by the caller.
func (c *Cache) Worker(name string) (*ateapi.Worker, error) {
	snap, err := c.snapshot()
	if err != nil {
		return nil, err
	}
	e, ok := snap.byName[name]
	if !ok {
		return nil, store.ErrNotFound
	}
	return e.worker.Load(), nil
}

// Forget removes a worker that a store write proved no longer exists. The
// normal delete watch remains authoritative, but this closes the short race in
// which scheduling selected a worker just after its row was deleted and before
// the watch event reached the cache.
func (c *Cache) Forget(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.entries[name]; !ok {
		return
	}
	delete(c.entries, name)
	c.snap.Store(buildSnapshot(c.entries, c.snap.Load()))
}

func (c *Cache) sync(ctx context.Context) (*store.WorkerWatch, error) {
	watch, err := c.store.WatchWorkers(ctx)
	if err != nil {
		return nil, fmt.Errorf("WatchWorkers: %w", err)
	}
	if err := c.relist(ctx); err != nil {
		watch.Close()
		return nil, err
	}
	return watch, nil
}

func (c *Cache) relist(ctx context.Context) error {
	var workers []*ateapi.Worker
	pageToken := ""
	for {
		page, err := c.store.ListWorkers(ctx, store.ListOptions{PageSize: relistPageSize, PageToken: pageToken})
		if err != nil {
			return fmt.Errorf("ListWorkers: %w", err)
		}
		workers = append(workers, page.Items...)
		if !page.HasNextPage() {
			break
		}
		pageToken = page.NextPageToken
	}
	newEntries := make(map[string]*workerEntry, len(workers))
	for _, w := range workers {
		newEntries[workerKey(w)] = newWorkerEntry(w)
	}
	snap := buildSnapshot(newEntries, c.snap.Load())
	c.mu.Lock()
	var changed []*ateapi.Worker
	for key, e := range newEntries {
		w := e.worker.Load()
		old, ok := c.entries[key]
		if !ok || old.worker.Load().GetMetadata().GetVersion() != w.GetMetadata().GetVersion() {
			changed = append(changed, w)
		}
	}
	c.entries = newEntries
	c.snap.Store(snap)
	handlers := c.handlers
	c.mu.Unlock()
	slog.InfoContext(ctx, "worker cache synced", slog.Int("count", len(newEntries)), slog.Int("changed", len(changed)))
	notify(handlers, changed...)
	return nil
}

func (c *Cache) nextRelistDelay() time.Duration {
	return wait.Jitter(c.relistInterval, relistJitterFactor)
}

func (c *Cache) watchEvents(ctx context.Context, watch *store.WorkerWatch) {
	timer := time.NewTimer(c.nextRelistDelay())
	defer timer.Stop()
	var batchBuf [maxEventBatch]store.WorkerEvent
	for {
		select {
		case event, ok := <-watch.Events:
			if !ok {
				watch = c.handleDisconnect(ctx, watch, timer)
				if watch == nil {
					return
				}
				continue
			}
			batch, closed := drainEvents(watch.Events, batchBuf[:0], event)
			if ctx.Err() != nil {
				clear(batch)
				c.ready.Store(false)
				watch.Close()
				return
			}
			c.applyBatch(batch)
			clear(batch)
			if closed {
				watch = c.handleDisconnect(ctx, watch, timer)
				if watch == nil {
					return
				}
			}
		case <-timer.C:
			if err := c.relist(ctx); err != nil {
				slog.WarnContext(ctx, "worker cache: periodic relist failed", slog.Any("err", err))
			}
			timer.Reset(c.nextRelistDelay())
		case <-ctx.Done():
			c.ready.Store(false)
			watch.Close()
			return
		}
	}
}

func (c *Cache) handleDisconnect(ctx context.Context, watch *store.WorkerWatch, timer *time.Timer) *store.WorkerWatch {
	c.ready.Store(false)
	watch.Close()
	if ctx.Err() != nil {
		return nil
	}
	slog.WarnContext(ctx, "worker cache: watch channel closed, resyncing")
	watch = c.resync(ctx)
	if watch == nil {
		return nil // context cancelled
	}
	c.ready.Store(true)
	// resync just completed a full relist; push the next periodic
	// relist out by a fresh jittered interval.
	timer.Reset(c.nextRelistDelay())
	return watch
}

// drainEvents appends first and any further events already buffered in ch up
// to cap(buf) without blocking, reporting whether ch closed during the drain.
func drainEvents(ch <-chan store.WorkerEvent, buf []store.WorkerEvent, first store.WorkerEvent) ([]store.WorkerEvent, bool) {
	buf = append(buf, first)
	for len(buf) < cap(buf) {
		select {
		case ev, ok := <-ch:
			if !ok {
				return buf, true
			}
			buf = append(buf, ev)
		default:
			return buf, false
		}
	}
	return buf, false
}

func (c *Cache) resync(ctx context.Context) *store.WorkerWatch {
	backoff := wait.Backoff{
		Duration: time.Second,
		Factor:   2.0,
		Cap:      30 * time.Second,
		Steps:    5,
	}
	var watch *store.WorkerWatch
	_ = backoff.DelayFunc().Until(ctx, true, false, func(ctx context.Context) (bool, error) {
		var err error
		watch, err = c.sync(ctx)
		if err != nil {
			slog.WarnContext(ctx, "worker cache resync failed", slog.Any("err", err))
			return false, nil
		}
		return true, nil
	})
	return watch
}

func (c *Cache) applyBatch(events []store.WorkerEvent) {
	c.mu.Lock()
	dirty := false
	var toNotify []*ateapi.Worker
	for _, event := range events {
		key := workerKey(event.Worker)
		switch event.Type {
		case store.WorkerEventDeleted:
			if _, ok := c.entries[key]; ok {
				delete(c.entries, key)
				dirty = true
			}
		case store.WorkerEventCreated, store.WorkerEventUpdated:
			entry, ok := c.entries[key]
			if !ok {
				c.entries[key] = newWorkerEntry(event.Worker)
				dirty = true
				if len(c.handlers) > 0 {
					toNotify = append(toNotify, event.Worker)
				}
				continue
			}
			existing := entry.worker.Load()
			existingVer := existing.GetMetadata().GetVersion()
			newVer := event.Worker.GetMetadata().GetVersion()
			if newVer < existingVer ||
				(existingVer > 0 && newVer == existingVer && existing.GetMetadata().GetUid() == event.Worker.GetMetadata().GetUid()) {
				continue
			}
			if event.Worker.GetNodeName() != entry.node ||
				hardware.SandboxClass(event.Worker.GetStatus()) != entry.sandboxClass ||
				!maps.Equal(event.Worker.GetLabels(), entry.labels) {
				// Allocate a fresh entry so readers on the previous snapshot keep
				// seeing a worker whose indexed attributes match that snapshot.
				c.entries[key] = newWorkerEntry(event.Worker)
				dirty = true
			} else {
				entry.worker.Store(event.Worker)
			}
			if len(c.handlers) > 0 {
				toNotify = append(toNotify, event.Worker)
			}
		}
	}
	if dirty {
		c.snap.Store(buildSnapshot(c.entries, c.snap.Load()))
	}
	handlers := c.handlers
	c.mu.Unlock()
	notify(handlers, toNotify...)
}

func workerKey(w *ateapi.Worker) string {
	return w.GetMetadata().GetName()
}
