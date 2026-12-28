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
	// i.e. everything but the inactive file cache. cgroup v1 reports it as
	// total_inactive_file, cgroup v2 as inactive_file.
	inactiveFile, ok := memoryStats.Stats["total_inactive_file"]
	if !ok {
		inactiveFile = memoryStats.Stats["inactive_file"]
	}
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
	if rss, ok := memoryStats.Stats["rss"]; ok {
		usage.RssBytes = &runtimeapi.UInt64Value{Value: rss}
	} else if anon, ok := memoryStats.Stats["anon"]; ok {
		usage.RssBytes = &runtimeapi.UInt64Value{Value: anon}
	}

	// A container without a memory limit has no meaningful amount available.
	if memoryStats.Limit > workingSet {
		usage.AvailableBytes = &runtimeapi.UInt64Value{Value: memoryStats.Limit - workingSet}
	}

	if pageFaults, ok := memoryStats.Stats["pgfault"]; ok {
		usage.PageFaults = &runtimeapi.UInt64Value{Value: pageFaults}
	}
	if majorPageFaults, ok := memoryStats.Stats["pgmajfault"]; ok {
		usage.MajorPageFaults = &runtimeapi.UInt64Value{Value: majorPageFaults}
	}

	return usage
}
