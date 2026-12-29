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
	"time"

	dockertypes "github.com/docker/docker/api/types"
	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func (ds *dockerService) getContainerStats(container *runtimeapi.Container) (*runtimeapi.ContainerStats, error) {
	containerID := container.Id
	statsJSON, err := ds.client.GetContainerStats(containerID)
	if err != nil {
		return nil, err
	}

	dockerStats := statsJSON.Stats
	timestamp := time.Now().UnixNano()
	containerStats := &runtimeapi.ContainerStats{
		Attributes: &runtimeapi.ContainerAttributes{
			Id:          containerID,
			Metadata:    container.Metadata,
			Labels:      container.Labels,
			Annotations: container.Annotations,
		},
		Cpu: &runtimeapi.CpuUsage{
			Timestamp: timestamp,
			UsageCoreNanoSeconds: &runtimeapi.UInt64Value{
				Value: dockerStats.CPUStats.CPUUsage.TotalUsage,
			},
		},
		Memory: toRuntimeAPIMemoryUsage(dockerStats.MemoryStats, timestamp),
	}

	cstat := ds.containerStatsCache.getStats(containerID)
	if cstat != nil && cstat.isInitialized() {
		containerStats.WritableLayer = &runtimeapi.FilesystemUsage{
			Timestamp: timestamp,
			FsId:      &runtimeapi.FilesystemIdentifier{Mountpoint: ds.dockerRootDir},
			UsedBytes: &runtimeapi.UInt64Value{Value: cstat.getContainerRWSize()},
		}
	}
	return containerStats, nil
}

// toRuntimeAPIMemoryUsage converts docker's memory statistics into the CRI
// representation, following the same mapping as cadvisor and containerd.
//
// UsageBytes in particular must be reported: the kubelet refuses to decrease a
// container's memory limit while it cannot tell how much memory that container
// is using, and its cadvisor fallback only applies when no memory stats are
// reported at all.
func toRuntimeAPIMemoryUsage(
	memoryStats dockertypes.MemoryStats,
	timestamp int64,
) *runtimeapi.MemoryUsage {
	// The working set is the usage that cannot be reclaimed under pressure,
	// i.e. everything but the inactive file cache
	inactiveFile, _ := firstStat(memoryStats.Stats, "total_inactive_file", "inactive_file")
	workingSet := memoryStats.Usage
	if workingSet > inactiveFile {
		workingSet -= inactiveFile
	} else {
		workingSet = 0
	}

	usage := &runtimeapi.MemoryUsage{
		Timestamp:       timestamp,
		UsageBytes:      &runtimeapi.UInt64Value{Value: memoryStats.Usage},
		WorkingSetBytes: &runtimeapi.UInt64Value{Value: workingSet},
	}

	// Anonymous memory is called rss on cgroup v1 and anon on cgroup v2.
	if rss, ok := firstStat(memoryStats.Stats, "total_rss", "rss", "anon"); ok {
		usage.RssBytes = &runtimeapi.UInt64Value{Value: rss}
	}

	// Docker reports no limit at all for a container that was not given one,
	// and there is nothing meaningful to report as available for it. For a
	// container that has a limit, the available amount is that limit minus the
	// working set, which is zero once the limit has been exhausted.
	if memoryStats.Limit > 0 {
		var available uint64
		if memoryStats.Limit > workingSet {
			available = memoryStats.Limit - workingSet
		}
		usage.AvailableBytes = &runtimeapi.UInt64Value{Value: available}
	}

	if pageFaults, ok := firstStat(memoryStats.Stats, "total_pgfault", "pgfault"); ok {
		usage.PageFaults = &runtimeapi.UInt64Value{Value: pageFaults}
	}
	if majorPageFaults, ok := firstStat(memoryStats.Stats, "total_pgmajfault", "pgmajfault"); ok {
		usage.MajorPageFaults = &runtimeapi.UInt64Value{Value: majorPageFaults}
	}

	return usage
}

// firstStat returns the value of the first of keys that is present in stats.
// cgroup v1 and v2 spell the same counter differently, and on cgroup v1 the
// unprefixed counters cover the container's own cgroup only while the total
// prefixed ones include its descendants. Containers that nest cgroups would
// otherwise be under-reported, so the hierarchical name is always tried first.
func firstStat(stats map[string]uint64, keys ...string) (uint64, bool) {
	for _, key := range keys {
		if value, ok := stats[key]; ok {
			return value, true
		}
	}
	return 0, false
}
