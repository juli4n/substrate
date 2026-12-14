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

package workercache

import (
	"fmt"
	"testing"
	"time"

	"go.ate.dev/substrate/api/ateapi/v1"
	"go.ate.dev/substrate/cmd/ateapi/internal/store"
)

func testWorker(name, node string, version int64) *ateapi.Worker {
	return testTypedWorker(name, node, "gvisor", map[string]string{"pool": "p0", "tier": "1"}, version)
}

func testTypedWorker(name, node, class string, lbls map[string]string, version int64) *ateapi.Worker {
	w := &ateapi.Worker{
		Metadata:  &ateapi.ResourceMetadata{Name: name, Version: version},
		WorkerPod: name,
		NodeName:  node,
		Labels:    lbls,
		Status:    &ateapi.WorkerStatus{},
	}
	if class != "" {
		w.Status.SandboxClasses = []*ateapi.WorkerSandboxClass{{SandboxClass: class}}
	}
	return w
}

func TestDrainEvents(t *testing.T) {
	tests := []struct {
		name       string
		bufCap     int
		queued     int
		closeAfter bool
		wantLen    int
		wantClosed bool
	}{
		{name: "no extra events buffered", bufCap: 8, queued: 0, wantLen: 1},
		{name: "drains all queued events below cap", bufCap: 8, queued: 4, wantLen: 5},
		{name: "caps drain at buffer capacity", bufCap: 4, queued: 6, wantLen: 4},
		{name: "drains queued events before closed channel", bufCap: 8, queued: 3, closeAfter: true, wantLen: 4, wantClosed: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ch := make(chan store.WorkerEvent, tc.queued+1)
			for i := range tc.queued {
				ch <- store.WorkerEvent{
					Type:   store.WorkerEventUpdated,
					Worker: testWorker(fmt.Sprintf("w-%d", i+1), "node-a", 1),
				}
			}
			if tc.closeAfter {
				close(ch)
			}
			buf := make([]store.WorkerEvent, 0, tc.bufCap)
			first := store.WorkerEvent{Type: store.WorkerEventUpdated, Worker: testWorker("w-0", "node-a", 1)}

			got, closed := drainEvents(ch, buf, first)
			if len(got) != tc.wantLen || closed != tc.wantClosed {
				t.Fatalf("drainEvents() = (%d events, closed=%v), want (%d events, closed=%v)", len(got), closed, tc.wantLen, tc.wantClosed)
			}
			if got[0].Worker.GetMetadata().GetName() != "w-0" {
				t.Errorf("got[0] = %q, want w-0", got[0].Worker.GetMetadata().GetName())
			}
		})
	}
}

func TestWorkerGroupKey_NoCollisions(t *testing.T) {
	pairs := [][2]string{
		{
			workerGroupKey("gvisor\x00a\x001", nil),
			workerGroupKey("gvisor", map[string]string{"a": "1"}),
		},
		{
			workerGroupKey("gvisor", map[string]string{"a": "1\x00b\x002"}),
			workerGroupKey("gvisor", map[string]string{"a": "1", "b": "2"}),
		},
		{
			workerGroupKey("1:6:gvisor1:a1:1", nil),
			workerGroupKey("gvisor", map[string]string{"a": "1"}),
		},
		{
			workerGroupKey("gvisor", map[string]string{"a:b": "c"}),
			workerGroupKey("gvisor", map[string]string{"a": "b:c"}),
		},
	}
	for i, p := range pairs {
		if p[0] == p[1] {
			t.Errorf("pair %d collided on key %q", i, p[0])
		}
	}
}

func TestApplyBatch_SnapshotRebuilds(t *testing.T) {
	c := New(nil, time.Hour)
	e0 := newWorkerEntry(testTypedWorker("w-0", "node-a", "", map[string]string{"pool": "p0"}, 1))
	c.entries["w-0"] = e0
	initialSnap := buildSnapshot(c.entries, nil)
	c.snap.Store(initialSnap)
	c.ready.Store(true)

	// Hot same-node, same-class, same-labels updates and replays must not rebuild the snapshot.
	c.applyBatch([]store.WorkerEvent{
		{Type: store.WorkerEventUpdated, Worker: testTypedWorker("w-0", "node-a", "", map[string]string{"pool": "p0"}, 2)},
		{Type: store.WorkerEventUpdated, Worker: testTypedWorker("w-0", "node-a", "", map[string]string{"pool": "p0"}, 2)},
		{Type: store.WorkerEventUpdated, Worker: testTypedWorker("w-0", "node-a", "", map[string]string{"pool": "p0"}, 1)},
	})
	if c.snap.Load() != initialSnap {
		t.Fatal("applyBatch() rebuilt snapshot on non-structural updates")
	}
	if got := e0.worker.Load().GetMetadata().GetVersion(); got != 2 {
		t.Fatalf("w-0 version = %d, want 2", got)
	}

	// Registering a sandbox class is structural and rebuilds the snapshot.
	c.applyBatch([]store.WorkerEvent{
		{Type: store.WorkerEventUpdated, Worker: testTypedWorker("w-0", "node-a", "gvisor", map[string]string{"pool": "p0"}, 3)},
	})
	afterRegister := c.snap.Load()
	if afterRegister == initialSnap {
		t.Fatal("applyBatch() did not rebuild snapshot after sandbox class changed")
	}
	if len(afterRegister.groups) != 1 || afterRegister.groups[0].sandboxClass != "gvisor" {
		t.Fatalf("groups after register = %+v, want 1 gvisor group", afterRegister.groups)
	}

	// Changing labels is structural and moves the worker to a new group.
	c.applyBatch([]store.WorkerEvent{
		{Type: store.WorkerEventUpdated, Worker: testTypedWorker("w-0", "node-a", "gvisor", map[string]string{"pool": "p1"}, 4)},
	})
	afterRelabel := c.snap.Load()
	if afterRelabel == afterRegister {
		t.Fatal("applyBatch() did not rebuild snapshot after labels changed")
	}
	if len(afterRelabel.groups) != 1 || afterRelabel.groups[0].labels["pool"] != "p1" {
		t.Fatalf("groups after relabel = %+v, want pool=p1", afterRelabel.groups)
	}

	// A burst of creates publishes one snapshot containing all of them.
	creates := make([]store.WorkerEvent, 10)
	for i := range creates {
		creates[i] = store.WorkerEvent{
			Type:   store.WorkerEventCreated,
			Worker: testWorker(fmt.Sprintf("w-new-%d", i), "node-b", 1),
		}
	}
	c.applyBatch(creates)
	afterCreates := c.snap.Load()
	if afterCreates == afterRelabel {
		t.Fatal("applyBatch() did not publish a new snapshot after creates")
	}
	if got := len(afterCreates.all); got != 11 {
		t.Fatalf("len(snap.all) = %d, want 11", got)
	}
	if got := len(afterCreates.byNode["node-b"]); got != 10 {
		t.Fatalf("len(snap.byNode[node-b]) = %d, want 10", got)
	}
	if got := len(afterCreates.groups); got != 2 {
		t.Fatalf("len(snap.groups) = %d, want 2", got)
	}
}

func TestApplyBatch_VersionAndUIDFencing(t *testing.T) {
	c := New(nil, time.Hour)
	var seen []int64
	c.handlers = append(c.handlers, func(w *ateapi.Worker) {
		seen = append(seen, w.GetMetadata().GetVersion())
	})

	wInit := testTypedWorker("w-0", "node-a", "gvisor", map[string]string{"pool": "p0"}, 1)
	wInit.Metadata.Uid = "uid-1"
	c.entries["w-0"] = newWorkerEntry(wInit)
	c.snap.Store(buildSnapshot(c.entries, nil))
	c.ready.Store(true)

	// Single out-of-order batch: v5 wins, older v3/v4 and duplicate v5 (same UID) are ignored.
	w5 := testTypedWorker("w-0", "node-a", "gvisor", map[string]string{"pool": "p0"}, 5)
	w5.Metadata.Uid = "uid-1"
	w3 := testTypedWorker("w-0", "node-a", "gvisor", map[string]string{"pool": "p0"}, 3)
	w3.Metadata.Uid = "uid-1"
	w4 := testTypedWorker("w-0", "node-a", "gvisor", map[string]string{"pool": "p0"}, 4)
	w4.Metadata.Uid = "uid-1"
	c.applyBatch([]store.WorkerEvent{
		{Type: store.WorkerEventUpdated, Worker: w5},
		{Type: store.WorkerEventUpdated, Worker: w3},
		{Type: store.WorkerEventUpdated, Worker: w4},
		{Type: store.WorkerEventUpdated, Worker: w5},
	})
	if got := c.entries["w-0"].worker.Load().GetMetadata().GetVersion(); got != 5 {
		t.Fatalf("w-0 version = %d, want 5", got)
	}
	if len(seen) != 1 || seen[0] != 5 {
		t.Fatalf("handler versions = %v, want [5]", seen)
	}

	// A recreated worker with a different UID at the same version is NOT skipped as a replay.
	w1Old := testTypedWorker("w-recreated", "node-a", "gvisor", nil, 1)
	w1Old.Metadata.Uid = "uid-old"
	w1New := testTypedWorker("w-recreated", "node-a", "gvisor", nil, 1)
	w1New.Metadata.Uid = "uid-new"
	c.applyBatch([]store.WorkerEvent{
		{Type: store.WorkerEventCreated, Worker: w1Old},
		{Type: store.WorkerEventCreated, Worker: w1New},
	})
	if got := c.entries["w-recreated"].worker.Load().GetMetadata().GetUid(); got != "uid-new" {
		t.Fatalf("w-recreated uid = %q, want uid-new", got)
	}

	// Unversioned (version 0) updates still apply.
	wZeroA := testTypedWorker("w-zero", "node-a", "gvisor", nil, 0)
	wZeroB := testTypedWorker("w-zero", "node-a", "gvisor", nil, 0)
	wZeroB.Status.Allocated = &ateapi.WorkerResources{Actors: 2}
	c.applyBatch([]store.WorkerEvent{
		{Type: store.WorkerEventCreated, Worker: wZeroA},
		{Type: store.WorkerEventUpdated, Worker: wZeroB},
	})
	if got := c.entries["w-zero"].worker.Load().GetStatus().GetAllocated().GetActors(); got != 2 {
		t.Fatalf("w-zero actors = %d, want 2", got)
	}
}

func BenchmarkApplyBatch(b *testing.B) {
	const fleetSize = 10000
	newSeeded := func() *Cache {
		c := New(nil, time.Hour)
		classes := []string{"gvisor", "microvm"}
		for i := range fleetSize {
			name := fmt.Sprintf("w-%d", i)
			pool := fmt.Sprintf("pool-%d", i%20)
			c.entries[name] = newWorkerEntry(testTypedWorker(name, fmt.Sprintf("node-%d", i/4), classes[i%2], map[string]string{"pool": pool, "tier": "1"}, 1))
		}
		c.snap.Store(buildSnapshot(c.entries, nil))
		c.ready.Store(true)
		return c
	}

	b.Run("hot-updates/batch=100", func(b *testing.B) {
		c := newSeeded()
		classes := []string{"gvisor", "microvm"}
		var batches [2][]store.WorkerEvent
		for p := range batches {
			batches[p] = make([]store.WorkerEvent, 100)
			for i := range batches[p] {
				pool := fmt.Sprintf("pool-%d", i%20)
				batches[p][i] = store.WorkerEvent{
					Type:   store.WorkerEventUpdated,
					Worker: testTypedWorker(fmt.Sprintf("w-%d", i), fmt.Sprintf("node-%d", i/4), classes[i%2], map[string]string{"pool": pool, "tier": "1"}, 2),
				}
			}
		}
		var ver int64 = 2
		b.ReportAllocs()
		for b.Loop() {
			batch := batches[ver&1]
			for i := range batch {
				batch[i].Worker.Metadata.Version = ver
			}
			ver++
			c.applyBatch(batch)
		}
	})

	b.Run("creates-unbatched/100x1", func(b *testing.B) {
		c := newSeeded()
		creates := make([]store.WorkerEvent, 100)
		deletes := make([]store.WorkerEvent, 100)
		for i := range creates {
			name := fmt.Sprintf("burst-%d", i)
			creates[i] = store.WorkerEvent{Type: store.WorkerEventCreated, Worker: testWorker(name, "node-burst", 1)}
			deletes[i] = store.WorkerEvent{Type: store.WorkerEventDeleted, Worker: testWorker(name, "node-burst", 1)}
		}
		b.ReportAllocs()
		for b.Loop() {
			for i := range creates {
				c.applyBatch(creates[i : i+1])
			}
			b.StopTimer()
			c.applyBatch(deletes)
			b.StartTimer()
		}
	})

	b.Run("creates-batched/1x100", func(b *testing.B) {
		c := newSeeded()
		creates := make([]store.WorkerEvent, 100)
		deletes := make([]store.WorkerEvent, 100)
		for i := range creates {
			name := fmt.Sprintf("burst-%d", i)
			creates[i] = store.WorkerEvent{Type: store.WorkerEventCreated, Worker: testWorker(name, "node-burst", 1)}
			deletes[i] = store.WorkerEvent{Type: store.WorkerEventDeleted, Worker: testWorker(name, "node-burst", 1)}
		}
		b.ReportAllocs()
		for b.Loop() {
			c.applyBatch(creates)
			b.StopTimer()
			c.applyBatch(deletes)
			b.StartTimer()
		}
	})
}
