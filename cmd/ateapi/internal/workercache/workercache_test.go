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

package workercache_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"go.ate.dev/substrate/api/ateapi/v1"
	"go.ate.dev/substrate/cmd/ateapi/internal/store"
	"go.ate.dev/substrate/cmd/ateapi/internal/workercache"
	"google.golang.org/protobuf/testing/protocmp"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/wait"
)

func TestCache_NotReadyBeforeStart(t *testing.T) {
	c := workercache.New(newFakeStore(), time.Hour)
	if _, err := c.Workers(); err == nil {
		t.Fatal("expected error from Workers before Start, got nil")
	}
	if _, err := c.Matching(workercache.Filter{}); err == nil {
		t.Fatal("expected error from Matching before Start, got nil")
	}
	if _, err := c.Matching(workercache.Filter{Nodes: []string{"node-a"}}); err == nil {
		t.Fatal("expected error from Matching(node) before Start, got nil")
	}
	if _, err := c.Worker(workerName("ns", "pod")); err == nil {
		t.Fatal("expected error from Worker before Start, got nil")
	}
}

func TestCache_SyncsOnStart(t *testing.T) {
	w1 := makeWorker("ns", "pod1", 1)
	w2 := makeWorker("ns", "pod2", 1)

	c := workercache.New(newFakeStore(w1, w2), time.Hour)
	ctx := t.Context()

	if err := c.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	got, err := c.Workers()
	if err != nil {
		t.Fatalf("Workers: %v", err)
	}
	if diff := cmp.Diff([]*ateapi.Worker{w1, w2}, got, protocmp.Transform(), workerSortOpt); diff != "" {
		t.Errorf("workers mismatch (-want +got):\n%s", diff)
	}
}

func TestCache_Worker(t *testing.T) {
	want := makeWorker("ns", "pod", 1)
	c := workercache.New(newFakeStore(want), time.Hour)
	if err := c.Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	got, err := c.Worker(workerName("ns", "pod"))
	if err != nil {
		t.Fatalf("Worker: %v", err)
	}
	if diff := cmp.Diff(want, got, protocmp.Transform()); diff != "" {
		t.Errorf("worker mismatch (-want +got):\n%s", diff)
	}
	if _, err := c.Worker(workerName("ns", "missing")); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing Worker error = %v, want store.ErrNotFound", err)
	}
}

func TestCache_CreatedEvent(t *testing.T) {
	fs := newFakeStore()
	c := workercache.New(fs, time.Hour)
	ctx := t.Context()

	if err := c.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	w := makeWorker("ns", "pod1", 1)
	fs.send(store.WorkerEvent{Type: store.WorkerEventCreated, Worker: w})

	eventually(t, func() bool {
		workers, err := c.Workers()
		return err == nil && len(workers) == 1
	}, 2*time.Second)

	got, _ := c.Workers()
	if diff := cmp.Diff([]*ateapi.Worker{w}, got, protocmp.Transform(), workerSortOpt); diff != "" {
		t.Errorf("workers mismatch (-want +got):\n%s", diff)
	}
}

func TestCache_UpdatedEvent_NewerVersionApplied(t *testing.T) {
	w := makeWorker("ns", "pod1", 1)
	fs := newFakeStore(w)
	c := workercache.New(fs, time.Hour)
	ctx := t.Context()

	if err := c.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	updated := makeWorker("ns", "pod1", 2)
	updated.Status.Allocated = &ateapi.WorkerResources{Actors: 1}
	fs.send(store.WorkerEvent{Type: store.WorkerEventUpdated, Worker: updated})

	eventually(t, func() bool {
		workers, err := c.Workers()
		if err != nil || len(workers) != 1 {
			return false
		}
		return workers[0].GetStatus().GetAllocated().GetActors() == 1
	}, 2*time.Second)

	got, _ := c.Workers()
	if diff := cmp.Diff([]*ateapi.Worker{updated}, got, protocmp.Transform(), workerSortOpt); diff != "" {
		t.Errorf("workers mismatch (-want +got):\n%s", diff)
	}
}

func TestCache_UpdatedEvent_OlderVersionIgnored(t *testing.T) {
	w := makeWorker("ns", "pod1", 5)
	fs := newFakeStore(w)
	c := workercache.New(fs, time.Hour)
	ctx := t.Context()

	if err := c.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Send a stale update followed by a sentinel we can detect.
	stale := makeWorker("ns", "pod1", 3)
	stale.Status.Allocated = &ateapi.WorkerResources{Actors: 7}
	fs.send(store.WorkerEvent{Type: store.WorkerEventUpdated, Worker: stale})

	sentinel := makeWorker("ns", "pod2", 1)
	fs.send(store.WorkerEvent{Type: store.WorkerEventCreated, Worker: sentinel})

	// Wait for the sentinel to be processed so we know the stale event was also handled.
	eventually(t, func() bool {
		workers, err := c.Workers()
		return err == nil && len(workers) == 2
	}, 2*time.Second)

	got, _ := c.Workers()
	if diff := cmp.Diff([]*ateapi.Worker{w, sentinel}, got, protocmp.Transform(), workerSortOpt); diff != "" {
		t.Errorf("workers mismatch (-want +got):\n%s", diff)
	}
}

func TestCache_DeletedEvent(t *testing.T) {
	w := makeWorker("ns", "pod1", 1)
	fs := newFakeStore(w)
	c := workercache.New(fs, time.Hour)
	ctx := t.Context()

	if err := c.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Delete events carry only the name.
	fs.send(store.WorkerEvent{
		Type:   store.WorkerEventDeleted,
		Worker: &ateapi.Worker{Metadata: &ateapi.ResourceMetadata{Name: workerName("ns", "pod1")}},
	})

	eventually(t, func() bool {
		workers, err := c.Workers()
		return err == nil && len(workers) == 0
	}, 2*time.Second)
}

func TestCache_Disconnect_ResyncsWithFreshSnapshot(t *testing.T) {
	w1 := makeWorker("ns", "pod1", 1)
	fs := newFakeStore(w1)
	c := workercache.New(fs, time.Hour)
	ctx := t.Context()

	if err := c.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Add a worker to the store snapshot and disconnect to trigger resync.
	w2 := makeWorker("ns", "pod2", 1)
	fs.setWorkers(w1, w2)
	fs.disconnect()

	// After resync the cache should reflect the updated snapshot.
	eventually(t, func() bool {
		workers, err := c.Workers()
		return err == nil && len(workers) == 2
	}, 2*time.Second)

	got, _ := c.Workers()
	if diff := cmp.Diff([]*ateapi.Worker{w1, w2}, got, protocmp.Transform(), workerSortOpt); diff != "" {
		t.Errorf("workers after resync (-want +got):\n%s", diff)
	}
}

func TestCache_MultipleDisconnects(t *testing.T) {
	fs := newFakeStore()
	c := workercache.New(fs, time.Hour)
	ctx := t.Context()

	if err := c.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Disconnect three times, each time adding a worker to the snapshot.
	for i := range 3 {
		pod := makeWorker("ns", string(rune('a'+i)), 1)
		fs.setWorkers(append(fs.workers[:i], pod)...)
		fs.disconnect()

		want := i + 1
		eventually(t, func() bool {
			workers, err := c.Workers()
			return err == nil && len(workers) == want
		}, 2*time.Second)
	}
}

func TestCache_WatchClosedOnListWorkersFailure(t *testing.T) {
	fs := newFakeStore()
	fs.listErr = errors.New("store unavailable")
	c := workercache.New(fs, time.Hour)

	if err := c.Start(t.Context()); err == nil {
		t.Fatal("expected Start to fail when ListWorkers errors")
	}

	fs.mu.Lock()
	closes := fs.closes
	fs.mu.Unlock()
	if closes != 1 {
		t.Fatalf("expected watch to be closed once on sync failure, got %d closes", closes)
	}
}

func TestCache_WatchClosedOnShutdown(t *testing.T) {
	fs := newFakeStore()
	c := workercache.New(fs, time.Hour)
	ctx, cancel := context.WithCancel(t.Context())

	if err := c.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	cancel()

	eventually(t, func() bool {
		fs.mu.Lock()
		defer fs.mu.Unlock()
		return fs.closes == 1
	}, 2*time.Second)
}

func TestCache_WatchClosedOnDisconnectAndShutdown(t *testing.T) {
	fs := newFakeStore()
	c := workercache.New(fs, time.Hour)
	ctx, cancel := context.WithCancel(t.Context())

	if err := c.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Disconnect: the old watch should be closed and a new one opened.
	fs.disconnect()
	eventually(t, func() bool {
		fs.mu.Lock()
		defer fs.mu.Unlock()
		return fs.closes == 1
	}, 2*time.Second)

	// Shutdown: the new watch should also be closed.
	cancel()
	eventually(t, func() bool {
		fs.mu.Lock()
		defer fs.mu.Unlock()
		return fs.closes == 2
	}, 2*time.Second)
}

func TestCache_Relist_RecoversFromMissedCreate(t *testing.T) {
	w1 := makeWorker("ns", "pod1", 1)
	fs := newFakeStore(w1)
	c := workercache.New(fs, 10*time.Millisecond)

	if err := c.Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Add a worker directly to the store without sending a watch event,
	// simulating a silent PUBLISH failure.
	w2 := makeWorker("ns", "pod2", 1)
	fs.setWorkers(w1, w2)

	eventually(t, func() bool {
		workers, err := c.Workers()
		return err == nil && len(workers) == 2
	}, 2*time.Second)

	got, _ := c.Workers()
	if diff := cmp.Diff([]*ateapi.Worker{w1, w2}, got, protocmp.Transform(), workerSortOpt); diff != "" {
		t.Errorf("workers after relist (-want +got):\n%s", diff)
	}
}

func TestCache_Relist_RecoversFromMissedDelete(t *testing.T) {
	w1 := makeWorker("ns", "pod1", 1)
	w2 := makeWorker("ns", "pod2", 1)
	fs := newFakeStore(w1, w2)
	c := workercache.New(fs, 10*time.Millisecond)

	if err := c.Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Remove a worker from the store without a watch event,
	// simulating a silent PUBLISH failure on delete.
	fs.setWorkers(w1)

	eventually(t, func() bool {
		workers, err := c.Workers()
		return err == nil && len(workers) == 1
	}, 2*time.Second)

	got, _ := c.Workers()
	if diff := cmp.Diff([]*ateapi.Worker{w1}, got, protocmp.Transform(), workerSortOpt); diff != "" {
		t.Errorf("workers after relist (-want +got):\n%s", diff)
	}
}

func TestCache_Relist_FailureIsNonFatal(t *testing.T) {
	w1 := makeWorker("ns", "pod1", 1)
	fs := newFakeStore(w1)
	c := workercache.New(fs, 10*time.Millisecond)

	if err := c.Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Make ListWorkers fail to simulate a transient store error.
	fs.mu.Lock()
	fs.listErr = errors.New("store unavailable")
	fs.mu.Unlock()

	// Wait long enough for at least one relist attempt.
	time.Sleep(50 * time.Millisecond)

	// Clear the error; the cache should still be usable with the old snapshot.
	fs.mu.Lock()
	fs.listErr = nil
	fs.mu.Unlock()

	workers, err := c.Workers()
	if err != nil {
		t.Fatalf("Workers: %v", err)
	}
	if diff := cmp.Diff([]*ateapi.Worker{w1}, workers, protocmp.Transform(), workerSortOpt); diff != "" {
		t.Errorf("workers mismatch (-want +got):\n%s", diff)
	}
}

type fakeStore struct {
	store.Interface

	mu        sync.Mutex
	workers   []*ateapi.Worker
	watchCh   chan store.WorkerEvent
	listErr   error       // if set, ListWorkers returns it
	closes    int         // number of times a returned watch was Closed
	listTimes []time.Time // timestamps of ListWorkers calls
}

func newFakeStore(workers ...*ateapi.Worker) *fakeStore {
	return &fakeStore{
		workers: workers,
		watchCh: make(chan store.WorkerEvent, 16),
	}
}

func (f *fakeStore) WatchWorkers(_ context.Context) (*store.WorkerWatch, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return store.NewWorkerWatch(f.watchCh, func() {
		f.mu.Lock()
		f.closes++
		f.mu.Unlock()
	}), nil
}

func (f *fakeStore) ListWorkers(_ context.Context, _ store.ListOptions) (store.ListResponse[*ateapi.Worker], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listTimes = append(f.listTimes, time.Now())
	if f.listErr != nil {
		return store.ListResponse[*ateapi.Worker]{}, f.listErr
	}
	out := make([]*ateapi.Worker, len(f.workers))
	copy(out, f.workers)
	return store.ListResponse[*ateapi.Worker]{Items: out}, nil
}

func (f *fakeStore) recordedListTimes() []time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]time.Time, len(f.listTimes))
	copy(out, f.listTimes)
	return out
}

func (f *fakeStore) send(event store.WorkerEvent) {
	f.mu.Lock()
	ch := f.watchCh
	f.mu.Unlock()
	ch <- event
}

func (f *fakeStore) setWorkers(workers ...*ateapi.Worker) {
	f.mu.Lock()
	f.workers = workers
	f.mu.Unlock()
}

func (f *fakeStore) disconnect() {
	f.mu.Lock()
	old := f.watchCh
	f.watchCh = make(chan store.WorkerEvent, 16)
	f.mu.Unlock()
	close(old)
}

// workerName stands in for the pod UID that names a real Worker. The tests only
// need it to be stable and unique per pod.
func workerName(namespace, pod string) string {
	return "uid-" + namespace + "-" + pod
}

func makeWorker(namespace, pod string, version int64) *ateapi.Worker {
	return &ateapi.Worker{
		Metadata: &ateapi.ResourceMetadata{
			Name:    workerName(namespace, pod),
			Version: version,
		},
		WorkerNamespace: namespace,
		WorkerPod:       pod,
		WorkerPodUid:    workerName(namespace, pod),
		Status:          &ateapi.WorkerStatus{},
	}
}

// workerSortOpt compares workers ignoring ordering.
var workerSortOpt = cmpopts.SortSlices(func(a, b *ateapi.Worker) bool {
	if a.GetWorkerNamespace() != b.GetWorkerNamespace() {
		return a.GetWorkerNamespace() < b.GetWorkerNamespace()
	}
	return a.GetWorkerPod() < b.GetWorkerPod()
})

// eventually polls condition every 10ms until it returns true or timeout elapses.
func eventually(t *testing.T, condition func() bool, timeout time.Duration) {
	t.Helper()
	err := wait.PollUntilContextTimeout(t.Context(), 10*time.Millisecond, timeout, true, func(context.Context) (bool, error) {
		return condition(), nil
	})
	if err != nil {
		t.Fatal("condition not met within timeout")
	}
}

// The watch may replay an event or deliver one out of order, so an event
// older than what the cache already holds must not regress it.
func TestCache_WatchEventsAreFenced(t *testing.T) {
	w := makeWorker("ns", "pod1", 1)
	fs := newFakeStore(w)
	c := workercache.New(fs, time.Hour)
	if err := c.Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	updated := makeWorker("ns", "pod1", 2)
	updated.Status.Allocated = &ateapi.WorkerResources{Actors: 1}
	fs.send(store.WorkerEvent{Type: store.WorkerEventUpdated, Worker: updated})
	eventually(t, func() bool {
		w, err := c.Worker(workerName("ns", "pod1"))
		return err == nil && w.GetMetadata().GetVersion() == 2 && w.GetStatus().GetAllocated().GetActors() == 1
	}, 2*time.Second)

	// A replayed and an older event must both be no-ops.
	fs.send(store.WorkerEvent{Type: store.WorkerEventUpdated, Worker: updated})
	fs.send(store.WorkerEvent{Type: store.WorkerEventUpdated, Worker: makeWorker("ns", "pod1", 1)})
	// Ordering on the channel means observing a later event proves the two
	// above were already applied.
	fs.send(store.WorkerEvent{Type: store.WorkerEventCreated, Worker: makeWorker("ns", "pod2", 1)})
	eventually(t, func() bool {
		_, err := c.Worker(workerName("ns", "pod2"))
		return err == nil
	}, 2*time.Second)

	got, err := c.Worker(workerName("ns", "pod1"))
	if err != nil {
		t.Fatalf("Worker: %v", err)
	}
	if got.GetMetadata().GetVersion() != 2 || got.GetStatus().GetAllocated().GetActors() != 1 {
		t.Fatalf("stale event regressed the cache to version %d", got.GetMetadata().GetVersion())
	}
}

// handlerRecorder records the Workers a Cache handler is called with.
type handlerRecorder struct {
	mu   sync.Mutex
	seen []*ateapi.Worker
}

func (h *handlerRecorder) handle(w *ateapi.Worker) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.seen = append(h.seen, w)
}

// versions returns the versions the handler saw for the named Worker, in order.
func (h *handlerRecorder) versions(name string) []int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []int64
	for _, w := range h.seen {
		if w.GetMetadata().GetName() == name {
			out = append(out, w.GetMetadata().GetVersion())
		}
	}
	return out
}

// A handler added after Start is first called with what the cache holds.
func TestCache_AddHandler_ReplaysCurrentWorkers(t *testing.T) {
	c := workercache.New(newFakeStore(makeWorker("ns", "pod1", 1), makeWorker("ns", "pod2", 3)), time.Hour)
	if err := c.Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	var h handlerRecorder
	c.AddHandler(h.handle)

	if diff := cmp.Diff([]int64{1}, h.versions(workerName("ns", "pod1"))); diff != "" {
		t.Errorf("pod1 versions (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]int64{3}, h.versions(workerName("ns", "pod2"))); diff != "" {
		t.Errorf("pod2 versions (-want +got):\n%s", diff)
	}
}

// A handler sees each change the cache applies, and not an event it fences
// off as stale or a delete.
func TestCache_AddHandler_SeesAppliedEvents(t *testing.T) {
	fs := newFakeStore(makeWorker("ns", "pod1", 2))
	c := workercache.New(fs, time.Hour)
	if err := c.Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	var h handlerRecorder
	c.AddHandler(h.handle)

	fs.send(store.WorkerEvent{Type: store.WorkerEventUpdated, Worker: makeWorker("ns", "pod1", 1)})
	fs.send(store.WorkerEvent{Type: store.WorkerEventUpdated, Worker: makeWorker("ns", "pod1", 3)})
	// Exact-version replay (as produced when local publish precedes the outbox poll) must be a no-op.
	fs.send(store.WorkerEvent{Type: store.WorkerEventUpdated, Worker: makeWorker("ns", "pod1", 3)})
	fs.send(store.WorkerEvent{Type: store.WorkerEventCreated, Worker: makeWorker("ns", "pod2", 1)})
	fs.send(store.WorkerEvent{Type: store.WorkerEventDeleted, Worker: makeWorker("ns", "pod2", 1)})
	eventually(t, func() bool {
		_, err := c.Worker(workerName("ns", "pod2"))
		return errors.Is(err, store.ErrNotFound) && len(h.versions(workerName("ns", "pod2"))) == 1
	}, 2*time.Second)

	if diff := cmp.Diff([]int64{2, 3}, h.versions(workerName("ns", "pod1"))); diff != "" {
		t.Errorf("pod1 versions (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]int64{1}, h.versions(workerName("ns", "pod2"))); diff != "" {
		t.Errorf("pod2 versions (-want +got):\n%s", diff)
	}
}

// A relist hands the handler each Worker it finds new or changed, so a change
// whose event was missed still reaches it, and leaves the rest alone.
func TestCache_AddHandler_SeesRelistChanges(t *testing.T) {
	unchanged := makeWorker("ns", "pod2", 1)
	fs := newFakeStore(makeWorker("ns", "pod1", 1), unchanged)
	c := workercache.New(fs, 20*time.Millisecond)
	if err := c.Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	var h handlerRecorder
	c.AddHandler(h.handle)

	fs.setWorkers(makeWorker("ns", "pod1", 5), unchanged, makeWorker("ns", "pod3", 1))
	eventually(t, func() bool {
		return len(h.versions(workerName("ns", "pod1"))) == 2 && len(h.versions(workerName("ns", "pod3"))) == 1
	}, 2*time.Second)
	// Let a few more relists run over the now-unchanged store.
	time.Sleep(100 * time.Millisecond)

	if diff := cmp.Diff([]int64{1, 5}, h.versions(workerName("ns", "pod1"))); diff != "" {
		t.Errorf("pod1 versions (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]int64{1}, h.versions(workerName("ns", "pod2"))); diff != "" {
		t.Errorf("pod2 versions (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]int64{1}, h.versions(workerName("ns", "pod3"))); diff != "" {
		t.Errorf("pod3 versions (-want +got):\n%s", diff)
	}
}

func TestNew_PanicsOnNonPositiveRelistInterval(t *testing.T) {
	for _, interval := range []time.Duration{0, -time.Second} {
		t.Run(interval.String(), func(t *testing.T) {
			defer func() {
				if r := recover(); r == nil {
					t.Fatalf("New(store, %v) did not panic, want panic", interval)
				}
			}()
			workercache.New(newFakeStore(), interval)
		})
	}
}

func TestCache_Relist_JitteredInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			interval    = 5 * time.Minute
			maxInterval = interval + interval/5
		)
		fs := newFakeStore(makeWorker("ns", "pod1", 1))
		c := workercache.New(fs, interval)
		ctx, cancel := context.WithCancel(t.Context())
		defer func() {
			cancel()
			synctest.Wait()
		}()

		if err := c.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}

		// No periodic relist should fire before the base interval elapses.
		time.Sleep(interval - time.Nanosecond)
		synctest.Wait()
		if got := len(fs.recordedListTimes()); got != 1 {
			t.Fatalf("ListWorkers calls before base interval = %d, want 1 (initial sync only)", got)
		}

		// Advance across enough virtual time for at least 20 periodic relists.
		time.Sleep(20 * maxInterval)
		synctest.Wait()

		times := fs.recordedListTimes()
		if len(times) < 21 {
			t.Fatalf("ListWorkers calls = %d, want at least 21", len(times))
		}
		seen := make(map[time.Duration]struct{})
		for i := 1; i < len(times); i++ {
			d := times[i].Sub(times[i-1])
			if d < interval || d > maxInterval {
				t.Fatalf("relist #%d interval = %v, want in [%v, %v]", i, d, interval, maxInterval)
			}
			seen[d] = struct{}{}
		}
		if len(seen) < 2 {
			t.Fatalf("expected jittered relist intervals to vary, got only %d distinct value(s)", len(seen))
		}
	})
}

func TestCache_Relist_ResetsTimerAfterDisconnectResync(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			interval    = 5 * time.Minute
			maxInterval = interval + interval/5
		)
		w1 := makeWorker("ns", "pod1", 1)
		fs := newFakeStore(w1)
		c := workercache.New(fs, interval)
		ctx, cancel := context.WithCancel(t.Context())
		defer func() {
			cancel()
			synctest.Wait()
		}()

		if err := c.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}

		// Disconnect near the end of the first interval; resync runs a full
		// relist and must push the next periodic relist out by a fresh interval.
		time.Sleep(4 * time.Minute)
		fs.disconnect()
		synctest.Wait()

		fs.mu.Lock()
		closes := fs.closes
		fs.mu.Unlock()
		if closes != 1 {
			t.Fatalf("watch closes after disconnect = %d, want 1", closes)
		}
		if got := len(fs.recordedListTimes()); got != 2 {
			t.Fatalf("ListWorkers calls after resync = %d, want 2", got)
		}

		// Add w2 silently and advance 4 more minutes (to t0+8m, well past the
		// original t0+6m upper bound). No periodic relist should fire yet.
		w2 := makeWorker("ns", "pod2", 1)
		fs.setWorkers(w1, w2)
		time.Sleep(4 * time.Minute)
		synctest.Wait()

		if got := len(fs.recordedListTimes()); got != 2 {
			t.Fatalf("ListWorkers calls 4m after resync = %d, want 2 (timer should have reset on resync)", got)
		}
		got, err := c.Workers()
		if err != nil {
			t.Fatalf("Workers: %v", err)
		}
		if diff := cmp.Diff([]*ateapi.Worker{w1}, got, protocmp.Transform(), workerSortOpt); diff != "" {
			t.Errorf("workers before reset relist (-want +got):\n%s", diff)
		}

		// Advance past resync + maxInterval (4m + 6m = 10m from t0); the
		// periodic relist must fire and pick up w2.
		time.Sleep(2 * time.Minute)
		synctest.Wait()

		times := fs.recordedListTimes()
		if len(times) != 3 {
			t.Fatalf("ListWorkers calls after reset interval = %d, want 3", len(times))
		}
		if d := times[2].Sub(times[1]); d < interval || d > maxInterval {
			t.Fatalf("periodic relist delay after resync = %v, want in [%v, %v]", d, interval, maxInterval)
		}
		got, err = c.Workers()
		if err != nil {
			t.Fatalf("Workers: %v", err)
		}
		if diff := cmp.Diff([]*ateapi.Worker{w1, w2}, got, protocmp.Transform(), workerSortOpt); diff != "" {
			t.Errorf("workers after periodic relist (-want +got):\n%s", diff)
		}
	})
}

func makeWorkerOnNode(namespace, pod, node string, version int64) *ateapi.Worker {
	w := makeWorker(namespace, pod, version)
	w.NodeName = node
	return w
}

func collectMatching(t *testing.T, c *workercache.Cache, filter workercache.Filter) []*ateapi.Worker {
	t.Helper()
	seq, err := c.Matching(filter)
	if err != nil {
		t.Fatalf("Matching(%+v): %v", filter, err)
	}
	return slices.Collect(seq)
}

func TestCache_Matching_ByNodeAndMutations(t *testing.T) {
	wA1 := makeWorkerOnNode("ns", "pod-a1", "node-a", 1)
	wA2 := makeWorkerOnNode("ns", "pod-a2", "node-a", 1)
	wB1 := makeWorkerOnNode("ns", "pod-b1", "node-b", 1)
	wC1 := makeWorkerOnNode("ns", "pod-c1", "node-c", 1)

	fs := newFakeStore(wA1, wA2, wB1, wC1)
	c := workercache.New(fs, time.Hour)
	if err := c.Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	if diff := cmp.Diff([]*ateapi.Worker{wA1, wA2, wB1, wC1}, collectMatching(t, c, workercache.Filter{}), protocmp.Transform(), workerSortOpt); diff != "" {
		t.Errorf("Matching({}) mismatch (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]*ateapi.Worker{wA1, wA2}, collectMatching(t, c, workercache.Filter{Nodes: []string{"node-a"}}), protocmp.Transform(), workerSortOpt); diff != "" {
		t.Errorf("Matching(node-a) mismatch (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]*ateapi.Worker{wA1, wA2, wC1}, collectMatching(t, c, workercache.Filter{Nodes: []string{"node-a", "node-c"}}), protocmp.Transform(), workerSortOpt); diff != "" {
		t.Errorf("Matching(node-a, node-c) mismatch (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]*ateapi.Worker{wA1, wA2}, collectMatching(t, c, workercache.Filter{Nodes: []string{"node-a", "node-a"}}), protocmp.Transform(), workerSortOpt); diff != "" {
		t.Errorf("Matching(duplicate node-a) mismatch (-want +got):\n%s", diff)
	}
	if got := collectMatching(t, c, workercache.Filter{Nodes: []string{"node-missing"}}); len(got) != 0 {
		t.Errorf("Matching(node-missing) = %d workers, want 0", len(got))
	}

	// Early break stops iteration cleanly.
	seq, err := c.Matching(workercache.Filter{})
	if err != nil {
		t.Fatalf("Matching({}): %v", err)
	}
	visited := 0
	for range seq {
		visited++
		break
	}
	if visited != 1 {
		t.Fatalf("early break visited = %d, want 1", visited)
	}

	// In-place status update on the same node is reflected immediately via Matching.
	wA1Updated := makeWorkerOnNode("ns", "pod-a1", "node-a", 2)
	wA1Updated.Status.Allocated = &ateapi.WorkerResources{Actors: 3}
	fs.send(store.WorkerEvent{Type: store.WorkerEventUpdated, Worker: wA1Updated})
	eventually(t, func() bool {
		w, err := c.Worker(workerName("ns", "pod-a1"))
		return err == nil && w.GetMetadata().GetVersion() == 2
	}, 2*time.Second)
	if diff := cmp.Diff([]*ateapi.Worker{wA1Updated, wA2}, collectMatching(t, c, workercache.Filter{Nodes: []string{"node-a"}}), protocmp.Transform(), workerSortOpt); diff != "" {
		t.Errorf("Matching(node-a) after update (-want +got):\n%s", diff)
	}

	// Capture an iterator before moving pod-a2 to node-b: the older snapshot
	// must keep yielding pod-a2 with node-a while new iterators see it on node-b.
	beforeMove, err := c.Matching(workercache.Filter{Nodes: []string{"node-a"}})
	if err != nil {
		t.Fatalf("Matching(node-a): %v", err)
	}
	wA2Moved := makeWorkerOnNode("ns", "pod-a2", "node-b", 2)
	fs.send(store.WorkerEvent{Type: store.WorkerEventUpdated, Worker: wA2Moved})
	eventually(t, func() bool {
		w, err := c.Worker(workerName("ns", "pod-a2"))
		return err == nil && w.GetNodeName() == "node-b"
	}, 2*time.Second)
	if diff := cmp.Diff([]*ateapi.Worker{wA1Updated, wA2}, slices.Collect(beforeMove), protocmp.Transform(), workerSortOpt); diff != "" {
		t.Errorf("pre-move Matching(node-a) snapshot drifted (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]*ateapi.Worker{wA1Updated}, collectMatching(t, c, workercache.Filter{Nodes: []string{"node-a"}}), protocmp.Transform(), workerSortOpt); diff != "" {
		t.Errorf("Matching(node-a) after move (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]*ateapi.Worker{wB1, wA2Moved}, collectMatching(t, c, workercache.Filter{Nodes: []string{"node-b"}}), protocmp.Transform(), workerSortOpt); diff != "" {
		t.Errorf("Matching(node-b) after move (-want +got):\n%s", diff)
	}

	// Forget removes the worker from both the full fleet and by-node index.
	c.Forget(workerName("ns", "pod-a1"))
	if got := collectMatching(t, c, workercache.Filter{Nodes: []string{"node-a"}}); len(got) != 0 {
		t.Errorf("Matching(node-a) after Forget = %d workers, want 0", len(got))
	}
	if diff := cmp.Diff([]*ateapi.Worker{wB1, wA2Moved, wC1}, collectMatching(t, c, workercache.Filter{}), protocmp.Transform(), workerSortOpt); diff != "" {
		t.Errorf("Matching({}) after Forget (-want +got):\n%s", diff)
	}

	// Delete removes the worker from both the full fleet and by-node index.
	fs.send(store.WorkerEvent{
		Type:   store.WorkerEventDeleted,
		Worker: &ateapi.Worker{Metadata: &ateapi.ResourceMetadata{Name: workerName("ns", "pod-c1")}},
	})
	eventually(t, func() bool {
		return len(collectMatching(t, c, workercache.Filter{Nodes: []string{"node-c"}})) == 0
	}, 2*time.Second)
	if diff := cmp.Diff([]*ateapi.Worker{wB1, wA2Moved}, collectMatching(t, c, workercache.Filter{}), protocmp.Transform(), workerSortOpt); diff != "" {
		t.Errorf("Matching({}) after delete (-want +got):\n%s", diff)
	}
}

func TestCache_ConcurrentReadsAndUpdates(t *testing.T) {
	classes := []string{"gvisor", "microvm"}
	initial := make([]*ateapi.Worker, 20)
	for i := range initial {
		initial[i] = makeTypedWorker("ns", fmt.Sprintf("pod-%d", i), fmt.Sprintf("node-%d", i%4), classes[i%2], map[string]string{"pool": fmt.Sprintf("p%d", i%2)}, 1)
	}
	fs := newFakeStore(initial...)
	c := workercache.New(fs, time.Hour)
	if err := c.Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	done := make(chan struct{})
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			node := fmt.Sprintf("node-%d", id)
			class := classes[id%2]
			pool := fmt.Sprintf("p%d", id%2)
			nodeFilter := workercache.Filter{Nodes: []string{node}}
			groupFilter := workercache.Filter{
				SandboxClass:     class,
				TemplateSelector: labels.SelectorFromSet(labels.Set{"pool": pool}),
			}
			for {
				select {
				case <-done:
					return
				default:
				}
				if seq, err := c.Matching(workercache.Filter{}); err == nil {
					for w := range seq {
						_ = w.GetStatus().GetAllocated().GetActors()
					}
				}
				if seq, err := c.Matching(nodeFilter); err == nil {
					for w := range seq {
						if w.GetNodeName() != node {
							t.Errorf("Matching(node=%q) yielded worker on %q", node, w.GetNodeName())
							return
						}
					}
				}
				if seq, err := c.Matching(groupFilter); err == nil {
					for w := range seq {
						if !groupFilter.Matches(w) {
							t.Errorf("Matching(group=%s/%s) yielded non-matching worker %q", class, pool, w.GetWorkerPod())
							return
						}
					}
				}
				_, _ = c.Worker(workerName("ns", fmt.Sprintf("pod-%d", id)))
			}
		}(g)
	}

	for v := int64(2); v <= 50; v++ {
		i := int(v % 20)
		w := makeTypedWorker("ns", fmt.Sprintf("pod-%d", i), fmt.Sprintf("node-%d", i%4), classes[i%2], map[string]string{"pool": fmt.Sprintf("p%d", i%2)}, v)
		w.Status.Allocated = &ateapi.WorkerResources{Actors: int32(v)}
		fs.send(store.WorkerEvent{Type: store.WorkerEventUpdated, Worker: w})
	}
	wNew := makeTypedWorker("ns", "pod-extra", "node-0", "", map[string]string{"pool": "p0"}, 1)
	fs.send(store.WorkerEvent{Type: store.WorkerEventCreated, Worker: wNew})
	fs.send(store.WorkerEvent{Type: store.WorkerEventUpdated, Worker: makeTypedWorker("ns", "pod-extra", "node-1", "gvisor", map[string]string{"pool": "p1"}, 2)})
	fs.send(store.WorkerEvent{
		Type:   store.WorkerEventDeleted,
		Worker: &ateapi.Worker{Metadata: &ateapi.ResourceMetadata{Name: workerName("ns", "pod-extra")}},
	})
	c.Forget(workerName("ns", "pod-19"))

	sentinel := makeTypedWorker("ns", "pod-sentinel", "node-0", "gvisor", map[string]string{"pool": "p0"}, 1)
	fs.send(store.WorkerEvent{Type: store.WorkerEventCreated, Worker: sentinel})
	eventually(t, func() bool {
		_, err := c.Worker(workerName("ns", "pod-sentinel"))
		return err == nil
	}, 2*time.Second)

	close(done)
	wg.Wait()
}

func TestCache_OutOfOrderBatchFencesOlderVersions(t *testing.T) {
	fs := newFakeStore(makeWorkerOnNode("ns", "pod1", "node-a", 1))
	c := workercache.New(fs, time.Hour)
	if err := c.Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	var h handlerRecorder
	c.AddHandler(h.handle)

	w5 := makeWorkerOnNode("ns", "pod1", "node-a", 5)
	w5.Status.Allocated = &ateapi.WorkerResources{Actors: 5}
	w3 := makeWorkerOnNode("ns", "pod1", "node-a", 3)
	w3.Status.Allocated = &ateapi.WorkerResources{Actors: 3}
	w4 := makeWorkerOnNode("ns", "pod1", "node-a", 4)
	w4.Status.Allocated = &ateapi.WorkerResources{Actors: 4}

	fs.send(store.WorkerEvent{Type: store.WorkerEventUpdated, Worker: w5})
	fs.send(store.WorkerEvent{Type: store.WorkerEventUpdated, Worker: w3})
	fs.send(store.WorkerEvent{Type: store.WorkerEventUpdated, Worker: w4})
	fs.send(store.WorkerEvent{Type: store.WorkerEventUpdated, Worker: w5})
	fs.send(store.WorkerEvent{Type: store.WorkerEventCreated, Worker: makeWorkerOnNode("ns", "sentinel", "node-a", 1)})

	// Wait on handler delivery of sentinel rather than c.Worker so notify for
	// earlier events in the same batch has completed.
	eventually(t, func() bool {
		return len(h.versions(workerName("ns", "sentinel"))) == 1
	}, 2*time.Second)

	got, err := c.Worker(workerName("ns", "pod1"))
	if err != nil {
		t.Fatalf("Worker: %v", err)
	}
	if got.GetMetadata().GetVersion() != 5 || got.GetStatus().GetAllocated().GetActors() != 5 {
		t.Fatalf("Worker(pod1) = v%d actors=%d, want v5 actors=5", got.GetMetadata().GetVersion(), got.GetStatus().GetAllocated().GetActors())
	}
	if diff := cmp.Diff([]int64{1, 5}, h.versions(workerName("ns", "pod1"))); diff != "" {
		t.Errorf("pod1 handler versions (-want +got):\n%s", diff)
	}
}

func makeTypedWorker(namespace, pod, node, class string, lbls map[string]string, version int64) *ateapi.Worker {
	w := makeWorkerOnNode(namespace, pod, node, version)
	w.Labels = lbls
	if class != "" {
		w.Status.SandboxClasses = []*ateapi.WorkerSandboxClass{{SandboxClass: class}}
	}
	return w
}

func TestCache_Matching_ByClassLabelsAndStructuralUpdates(t *testing.T) {
	w0 := makeTypedWorker("ns", "pod-0", "node-1", "gvisor", map[string]string{"pool": "a", "tier": "1"}, 1)
	w1 := makeTypedWorker("ns", "pod-1", "node-1", "microvm", map[string]string{"pool": "a", "tier": "1"}, 1)
	w2 := makeTypedWorker("ns", "pod-2", "node-2", "gvisor", map[string]string{"pool": "b", "tier": "1"}, 1)
	w3 := makeTypedWorker("ns", "pod-3", "node-2", "gvisor", map[string]string{"pool": "a", "tier": "2"}, 1)
	w4 := makeTypedWorker("ns", "pod-4", "node-3", "gvisor", map[string]string{"pool": "a", "tier": "1"}, 1)
	w5 := makeTypedWorker("ns", "pod-5", "node-3", "", map[string]string{"pool": "a", "tier": "1"}, 1) // unregistered
	w6 := makeTypedWorker("ns", "pod-6", "node-4", "gvisor", nil, 1)                                   // nil labels

	fs := newFakeStore(w0, w1, w2, w3, w4, w5, w6)
	c := workercache.New(fs, time.Hour)
	if err := c.Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	poolA := labels.SelectorFromSet(labels.Set{"pool": "a"})
	tier1 := labels.SelectorFromSet(labels.Set{"tier": "1"})
	notPoolA, err := labels.Parse("pool!=a")
	if err != nil {
		t.Fatalf("labels.Parse: %v", err)
	}
	hasPool, err := labels.Parse("pool")
	if err != nil {
		t.Fatalf("labels.Parse: %v", err)
	}

	tests := []struct {
		name   string
		filter workercache.Filter
		want   []*ateapi.Worker
	}{
		{
			name:   "empty filter yields all workers",
			filter: workercache.Filter{},
			want:   []*ateapi.Worker{w0, w1, w2, w3, w4, w5, w6},
		},
		{
			name:   "empty selectors behave as unconstrained",
			filter: workercache.Filter{TemplateSelector: labels.Everything(), ActorSelector: labels.Everything()},
			want:   []*ateapi.Worker{w0, w1, w2, w3, w4, w5, w6},
		},
		{
			name:   "labels.Nothing template selector yields empty",
			filter: workercache.Filter{TemplateSelector: labels.Nothing()},
			want:   nil,
		},
		{
			name:   "labels.Nothing actor selector yields empty",
			filter: workercache.Filter{ActorSelector: labels.Nothing()},
			want:   nil,
		},
		{
			name:   "labels.Nothing combined with node yields empty",
			filter: workercache.Filter{Nodes: []string{"node-1"}, TemplateSelector: labels.Nothing()},
			want:   nil,
		},
		{
			name:   "inequality selector matches nil labels too",
			filter: workercache.Filter{TemplateSelector: notPoolA},
			want:   []*ateapi.Worker{w2, w6},
		},
		{
			name:   "exists selector excludes nil labels",
			filter: workercache.Filter{SandboxClass: "gvisor", TemplateSelector: hasPool},
			want:   []*ateapi.Worker{w0, w2, w3, w4},
		},
		{
			name:   "sandbox class only",
			filter: workercache.Filter{SandboxClass: "gvisor"},
			want:   []*ateapi.Worker{w0, w2, w3, w4, w6},
		},
		{
			name:   "template selector only spans classes",
			filter: workercache.Filter{TemplateSelector: poolA},
			want:   []*ateapi.Worker{w0, w1, w3, w4, w5},
		},
		{
			name:   "sandbox class and both selectors",
			filter: workercache.Filter{SandboxClass: "gvisor", TemplateSelector: poolA, ActorSelector: tier1},
			want:   []*ateapi.Worker{w0, w4},
		},
		{
			name:   "single node combined with class and selector",
			filter: workercache.Filter{Nodes: []string{"node-1"}, SandboxClass: "gvisor", TemplateSelector: poolA},
			want:   []*ateapi.Worker{w0},
		},
		{
			name:   "multiple nodes combined with class and selector",
			filter: workercache.Filter{Nodes: []string{"node-1", "node-2", "node-1"}, SandboxClass: "gvisor", TemplateSelector: poolA},
			want:   []*ateapi.Worker{w0, w3},
		},
	}

	allWorkers := []*ateapi.Worker{w0, w1, w2, w3, w4, w5, w6}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := collectMatching(t, c, tc.filter)
			if diff := cmp.Diff(tc.want, got, protocmp.Transform(), workerSortOpt); diff != "" {
				t.Errorf("Matching(%+v) mismatch (-want +got):\n%s", tc.filter, diff)
			}
			// Verify Filter.Matches agrees with Cache.Matching on every worker.
			var wantFromMatches []*ateapi.Worker
			for _, w := range allWorkers {
				if tc.filter.Matches(w) {
					wantFromMatches = append(wantFromMatches, w)
				}
			}
			if diff := cmp.Diff(wantFromMatches, got, protocmp.Transform(), workerSortOpt); diff != "" {
				t.Errorf("Filter.Matches disagrees with Cache.Matching (-Matches +Cache):\n%s", diff)
			}
		})
	}

	// Mutating filter.Nodes after Matching returns must not affect iteration.
	nodes := []string{"node-1", "node-2"}
	seqNodes, err := c.Matching(workercache.Filter{Nodes: nodes, SandboxClass: "gvisor", TemplateSelector: poolA})
	if err != nil {
		t.Fatalf("Matching(nodes): %v", err)
	}
	nodes[0] = "node-3"
	nodes[1] = "node-4"
	if diff := cmp.Diff([]*ateapi.Worker{w0, w3}, slices.Collect(seqNodes), protocmp.Transform(), workerSortOpt); diff != "" {
		t.Errorf("Matching(nodes) affected by caller slice mutation (-want +got):\n%s", diff)
	}

	// Capture an iterator before w5 registers as gvisor and w2 relabels from pool=b to pool=a.
	gvisorPoolA := workercache.Filter{SandboxClass: "gvisor", TemplateSelector: poolA, ActorSelector: tier1}
	beforeChange, err := c.Matching(gvisorPoolA)
	if err != nil {
		t.Fatalf("Matching: %v", err)
	}

	w5Registered := makeTypedWorker("ns", "pod-5", "node-3", "gvisor", map[string]string{"pool": "a", "tier": "1"}, 2)
	w2Relabeled := makeTypedWorker("ns", "pod-2", "node-2", "gvisor", map[string]string{"pool": "a", "tier": "1"}, 2)
	fs.send(store.WorkerEvent{Type: store.WorkerEventUpdated, Worker: w5Registered})
	fs.send(store.WorkerEvent{Type: store.WorkerEventUpdated, Worker: w2Relabeled})

	eventually(t, func() bool {
		return len(collectMatching(t, c, gvisorPoolA)) == 4
	}, 2*time.Second)

	// The pre-change iterator must still yield only the pre-change matching workers.
	if diff := cmp.Diff([]*ateapi.Worker{w0, w4}, slices.Collect(beforeChange), protocmp.Transform(), workerSortOpt); diff != "" {
		t.Errorf("pre-change Matching snapshot drifted (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]*ateapi.Worker{w0, w2Relabeled, w4, w5Registered}, collectMatching(t, c, gvisorPoolA), protocmp.Transform(), workerSortOpt); diff != "" {
		t.Errorf("post-change Matching mismatch (-want +got):\n%s", diff)
	}
}
