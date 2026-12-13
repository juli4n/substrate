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
	"fmt"
	"testing"
	"time"

	"go.ate.dev/substrate/api/ateapi/v1"
	"go.ate.dev/substrate/cmd/ateapi/internal/workercache"
)

// BenchmarkWorkers times Workers(), which copies the fleet into a slice for
// periodic metric observers.
func BenchmarkWorkers(b *testing.B) {
	for _, n := range []int{100, 1000, 10000} {
		workers := make([]*ateapi.Worker, 0, n)
		for i := range n {
			workers = append(workers, makeWorkerOnNode("ns", fmt.Sprintf("w-%d", i), fmt.Sprintf("node-%d", i/4), 1))
		}
		c := workercache.New(newFakeStore(workers...), time.Hour)
		ctx, cancel := context.WithCancel(context.Background())
		if err := c.Start(ctx); err != nil {
			cancel()
			b.Fatal(err)
		}
		b.Run(fmt.Sprintf("n=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := c.Workers(); err != nil {
					b.Fatal(err)
				}
			}
		})
		cancel()
	}
}

// BenchmarkMatching times the lock-free, zero-copy iterator that Schedule uses
// for both full-fleet and single-node (pinned) lookups.
func BenchmarkMatching(b *testing.B) {
	for _, n := range []int{100, 1000, 10000} {
		workers := make([]*ateapi.Worker, 0, n)
		for i := range n {
			workers = append(workers, makeWorkerOnNode("ns", fmt.Sprintf("w-%d", i), fmt.Sprintf("node-%d", i/4), 1))
		}
		c := workercache.New(newFakeStore(workers...), time.Hour)
		ctx, cancel := context.WithCancel(context.Background())
		if err := c.Start(ctx); err != nil {
			cancel()
			b.Fatal(err)
		}
		pinnedFilter := workercache.Filter{Nodes: []string{fmt.Sprintf("node-%d", (n/2)/4)}}
		b.Run(fmt.Sprintf("all/n=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				seq, err := c.Matching(workercache.Filter{})
				if err != nil {
					b.Fatal(err)
				}
				count := 0
				for range seq {
					count++
				}
				if count != n {
					b.Fatalf("Matching({}) yielded %d workers, want %d", count, n)
				}
			}
		})
		b.Run(fmt.Sprintf("by-node/n=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				seq, err := c.Matching(pinnedFilter)
				if err != nil {
					b.Fatal(err)
				}
				count := 0
				for range seq {
					count++
				}
				if count != 4 {
					b.Fatalf("Matching(%+v) yielded %d workers, want 4", pinnedFilter, count)
				}
			}
		})
		cancel()
	}
}
