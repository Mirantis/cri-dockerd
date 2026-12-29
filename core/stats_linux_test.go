//go:build linux
// +build linux

/*
Copyright 2021 Mirantis

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package core

import (
	"testing"

	dockertypes "github.com/docker/docker/api/types"
	"github.com/stretchr/testify/assert"
	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestToRuntimeAPIMemoryUsage(t *testing.T) {
	const timestamp = int64(1766000000000000000)

	for _, test := range []struct {
		msg         string
		memoryStats dockertypes.MemoryStats
		expected    *runtimeapi.MemoryUsage
	}{{
		msg: "cgroup v2",
		memoryStats: dockertypes.MemoryStats{
			Usage: 100 << 20,
			Limit: 200 << 20,
			Stats: map[string]uint64{
				"inactive_file": 30 << 20,
				"anon":          60 << 20,
				"pgfault":       4096,
				"pgmajfault":    12,
			},
		},
		expected: &runtimeapi.MemoryUsage{
			Timestamp:       timestamp,
			UsageBytes:      &runtimeapi.UInt64Value{Value: 100 << 20},
			WorkingSetBytes: &runtimeapi.UInt64Value{Value: 70 << 20},
			AvailableBytes:  &runtimeapi.UInt64Value{Value: 130 << 20},
			RssBytes:        &runtimeapi.UInt64Value{Value: 60 << 20},
			PageFaults:      &runtimeapi.UInt64Value{Value: 4096},
			MajorPageFaults: &runtimeapi.UInt64Value{Value: 12},
		},
	}, {
		msg: "cgroup v1, where total_inactive_file wins over inactive_file",
		memoryStats: dockertypes.MemoryStats{
			Usage: 100 << 20,
			Limit: 200 << 20,
			Stats: map[string]uint64{
				"inactive_file":       10 << 20,
				"total_inactive_file": 30 << 20,
				"rss":                 60 << 20,
			},
		},
		expected: &runtimeapi.MemoryUsage{
			Timestamp:       timestamp,
			UsageBytes:      &runtimeapi.UInt64Value{Value: 100 << 20},
			WorkingSetBytes: &runtimeapi.UInt64Value{Value: 70 << 20},
			AvailableBytes:  &runtimeapi.UInt64Value{Value: 130 << 20},
			RssBytes:        &runtimeapi.UInt64Value{Value: 60 << 20},
		},
	}, {
		msg: "no limit set, so nothing is reported as available",
		memoryStats: dockertypes.MemoryStats{
			Usage: 10 << 20,
			Stats: map[string]uint64{"inactive_file": 1 << 20, "anon": 8 << 20},
		},
		expected: &runtimeapi.MemoryUsage{
			Timestamp:       timestamp,
			UsageBytes:      &runtimeapi.UInt64Value{Value: 10 << 20},
			WorkingSetBytes: &runtimeapi.UInt64Value{Value: 9 << 20},
			RssBytes:        &runtimeapi.UInt64Value{Value: 8 << 20},
		},
	}, {
		msg: "inactive file cache larger than usage does not underflow",
		memoryStats: dockertypes.MemoryStats{
			Usage: 1 << 20,
			Limit: 200 << 20,
			Stats: map[string]uint64{"inactive_file": 4 << 20},
		},
		expected: &runtimeapi.MemoryUsage{
			Timestamp:       timestamp,
			UsageBytes:      &runtimeapi.UInt64Value{Value: 1 << 20},
			WorkingSetBytes: &runtimeapi.UInt64Value{Value: 0},
			AvailableBytes:  &runtimeapi.UInt64Value{Value: 200 << 20},
		},
	}, {
		msg: "an exhausted limit reports zero available rather than nothing",
		memoryStats: dockertypes.MemoryStats{
			Usage: 200 << 20,
			Limit: 200 << 20,
			Stats: map[string]uint64{"inactive_file": 0, "anon": 200 << 20},
		},
		expected: &runtimeapi.MemoryUsage{
			Timestamp:       timestamp,
			UsageBytes:      &runtimeapi.UInt64Value{Value: 200 << 20},
			WorkingSetBytes: &runtimeapi.UInt64Value{Value: 200 << 20},
			AvailableBytes:  &runtimeapi.UInt64Value{Value: 0},
			RssBytes:        &runtimeapi.UInt64Value{Value: 200 << 20},
		},
	}, {
		msg: "cgroup v1 hierarchical counters win over the cgroup-local ones",
		memoryStats: dockertypes.MemoryStats{
			Usage: 100 << 20,
			Limit: 200 << 20,
			Stats: map[string]uint64{
				"total_inactive_file": 30 << 20,
				"rss":                 20 << 20,
				"total_rss":           60 << 20,
				"pgfault":             1024,
				"total_pgfault":       4096,
				"pgmajfault":          3,
				"total_pgmajfault":    12,
			},
		},
		expected: &runtimeapi.MemoryUsage{
			Timestamp:       timestamp,
			UsageBytes:      &runtimeapi.UInt64Value{Value: 100 << 20},
			WorkingSetBytes: &runtimeapi.UInt64Value{Value: 70 << 20},
			AvailableBytes:  &runtimeapi.UInt64Value{Value: 130 << 20},
			RssBytes:        &runtimeapi.UInt64Value{Value: 60 << 20},
			PageFaults:      &runtimeapi.UInt64Value{Value: 4096},
			MajorPageFaults: &runtimeapi.UInt64Value{Value: 12},
		},
	}, {
		msg:         "a runtime that reports nothing still reports a usage of zero",
		memoryStats: dockertypes.MemoryStats{},
		expected: &runtimeapi.MemoryUsage{
			Timestamp:       timestamp,
			UsageBytes:      &runtimeapi.UInt64Value{Value: 0},
			WorkingSetBytes: &runtimeapi.UInt64Value{Value: 0},
		},
	}} {
		t.Run(test.msg, func(t *testing.T) {
			assert.Equal(t, test.expected, toRuntimeAPIMemoryUsage(test.memoryStats, timestamp))
		})
	}
}
