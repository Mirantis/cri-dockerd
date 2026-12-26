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

package libdocker

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	dockertypes "github.com/docker/docker/api/types"
	dockerbackend "github.com/docker/docker/api/types/backend"
	dockercontainer "github.com/docker/docker/api/types/container"
	dockerevents "github.com/docker/docker/api/types/events"
	dockerfilters "github.com/docker/docker/api/types/filters"
	dockerimagetypes "github.com/docker/docker/api/types/image"
	dockerregistry "github.com/docker/docker/api/types/registry"
	"github.com/sirupsen/logrus"
)

const (
	// Cached lists are dropped as soon as docker reports a change. The maximum
	// ages only bound how long a list can be wrong if docker changes something
	// without emitting an event.
	containerListMaxAge = 10 * time.Second
	imageListMaxAge     = 5 * time.Minute

	// The delay before resubscribing to docker events doubles with every attempt. The
	// events may never be available, for example behind a proxy that rejects them.
	minEventsRetryInterval = time.Second
	maxEventsRetryInterval = time.Minute
)

// EventSource streams docker events.
type EventSource interface {
	Events(
		ctx context.Context,
		options dockerevents.ListOptions,
	) (<-chan dockerevents.Message, <-chan error)
}

// cachingInterface wraps a DockerClientInterface and answers repeated
// ListContainers and ListImages calls from memory until docker reports a change.
//
// The kubelet lists containers several times per second and images several times
// per minute, even when nothing is happening on the node. These calls are
// expensive for dockerd, which resolves the image of every listed container and
// walks the content of every listed image.
type cachingInterface struct {
	DockerClientInterface
	containers *listCache[dockertypes.Container]
	images     *listCache[dockerimagetypes.Summary]
}

// NewCachingInterface creates a DockerClientInterface that caches the container and
// image lists of an existing DockerClientInterface. It watches source for changes until
// ctx is done. Nothing is cached while the event stream is down.
func NewCachingInterface(
	ctx context.Context,
	client DockerClientInterface,
	source EventSource,
) DockerClientInterface {
	c := newCachingInterface(client)
	go c.watch(ctx, source)
	return c
}

func newCachingInterface(client DockerClientInterface) *cachingInterface {
	return &cachingInterface{
		DockerClientInterface: client,
		containers:            newListCache[dockertypes.Container](containerListMaxAge),
		images:                newListCache[dockerimagetypes.Summary](imageListMaxAge),
	}
}

// watch keeps the caches in sync with docker events until ctx is done.
func (c *cachingInterface) watch(ctx context.Context, source EventSource) {
	retryInterval := minEventsRetryInterval
	for {
		started := time.Now()
		err := c.watchOnce(ctx, source)
		c.setEnabled(false)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > maxEventsRetryInterval {
			retryInterval = minEventsRetryInterval
		}
		logrus.Warnf(
			"No docker events, not caching container and image lists. Retrying in %v: %v",
			retryInterval,
			err,
		)
		select {
		case <-ctx.Done():
			return
		case <-time.After(retryInterval):
		}
		retryInterval = min(2*retryInterval, maxEventsRetryInterval)
	}
}

// watchOnce handles a single event stream and returns when it ends.
func (c *cachingInterface) watchOnce(ctx context.Context, source EventSource) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Docker answers the request before it subscribes to events. Asking for past
	// events makes it replay the ones that would be lost in between.
	now := time.Now()
	messages, errs := source.Events(ctx, dockerevents.ListOptions{
		Since: fmt.Sprintf("%d.%09d", now.Unix(), now.Nanosecond()),
		Filters: dockerfilters.NewArgs(
			dockerfilters.Arg("type", string(dockerevents.ContainerEventType)),
			dockerfilters.Arg("type", string(dockerevents.ImageEventType)),
		),
	})
	// A failed request has already reported its error here.
	select {
	case err := <-errs:
		return err
	default:
	}
	c.setEnabled(true)

	for {
		select {
		case err := <-errs:
			return err
		case m := <-messages:
			c.handleEvent(m)
		}
	}
}

func (c *cachingInterface) setEnabled(enabled bool) {
	c.containers.setEnabled(enabled)
	c.images.setEnabled(enabled)
}

func (c *cachingInterface) handleEvent(m dockerevents.Message) {
	switch m.Type {
	case dockerevents.ContainerEventType:
		// Exec probes and health checks emit these all the time, and neither
		// changes what we use from the container list.
		action := string(m.Action)
		if strings.HasPrefix(action, "exec_") ||
			strings.HasPrefix(action, string(dockerevents.ActionHealthStatus)) {
			return
		}
		c.containers.invalidate()
	case dockerevents.ImageEventType:
		c.invalidateImages()
	}
}

// invalidateImages also drops the container lists, because they include the name that
// the image of each container currently resolves to.
func (c *cachingInterface) invalidateImages() {
	c.images.invalidate()
	c.containers.invalidate()
}

func (c *cachingInterface) ListContainers(
	options dockercontainer.ListOptions,
) ([]dockertypes.Container, error) {
	return c.containers.get(options, func() ([]dockertypes.Container, error) {
		return c.DockerClientInterface.ListContainers(options)
	})
}

func (c *cachingInterface) ListImages(
	opts dockerimagetypes.ListOptions,
) ([]dockerimagetypes.Summary, error) {
	return c.images.get(opts, func() ([]dockerimagetypes.Summary, error) {
		return c.DockerClientInterface.ListImages(opts)
	})
}

// The operations below invalidate the lists directly instead of waiting for the event, so
// that callers always see the result of their own changes. They do so even on failure,
// because a failed or timed out operation may still have changed something.

func (c *cachingInterface) CreateContainer(
	opts dockerbackend.ContainerCreateConfig,
) (*dockercontainer.CreateResponse, error) {
	defer c.containers.invalidate()
	return c.DockerClientInterface.CreateContainer(opts)
}

func (c *cachingInterface) StartContainer(id string) error {
	defer c.containers.invalidate()
	return c.DockerClientInterface.StartContainer(id)
}

func (c *cachingInterface) StopContainer(id string, timeout time.Duration) error {
	defer c.containers.invalidate()
	return c.DockerClientInterface.StopContainer(id, timeout)
}

func (c *cachingInterface) UpdateContainerResources(
	id string,
	updateConfig dockercontainer.UpdateConfig,
) error {
	defer c.containers.invalidate()
	return c.DockerClientInterface.UpdateContainerResources(id, updateConfig)
}

func (c *cachingInterface) RemoveContainer(id string, opts dockercontainer.RemoveOptions) error {
	defer c.containers.invalidate()
	return c.DockerClientInterface.RemoveContainer(id, opts)
}

func (c *cachingInterface) PullImage(
	image string,
	auth dockerregistry.AuthConfig,
	opts dockerimagetypes.PullOptions,
) error {
	defer c.invalidateImages()
	return c.DockerClientInterface.PullImage(image, auth, opts)
}

func (c *cachingInterface) RemoveImage(
	image string,
	opts dockerimagetypes.RemoveOptions,
) ([]dockerimagetypes.DeleteResponse, error) {
	defer c.invalidateImages()
	return c.DockerClientInterface.RemoveImage(image, opts)
}

// listCache caches the results of a list call by its options.
type listCache[T any] struct {
	maxAge time.Duration

	mu      sync.Mutex
	enabled bool
	// generation changes on every invalidation. It keeps a list that was requested
	// before an invalidation from being cached after it.
	generation uint64
	entries    map[string]listEntry[T]
}

type listEntry[T any] struct {
	items     []T
	requested time.Time
}

func newListCache[T any](maxAge time.Duration) *listCache[T] {
	return &listCache[T]{maxAge: maxAge, entries: make(map[string]listEntry[T])}
}

// get returns the cached list for the given options, or calls list to get a new one.
func (l *listCache[T]) get(options any, list func() ([]T, error)) ([]T, error) {
	b, err := json.Marshal(options)
	if err != nil {
		return list()
	}
	key := string(b)

	l.mu.Lock()
	entry, ok := l.entries[key]
	generation := l.generation
	l.mu.Unlock()
	if ok && time.Since(entry.requested) < l.maxAge {
		return slices.Clone(entry.items), nil
	}

	requested := time.Now()
	items, err := list()
	if err != nil {
		return nil, err
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.enabled && l.generation == generation {
		l.entries[key] = listEntry[T]{items: slices.Clone(items), requested: requested}
	}
	return items, nil
}

func (l *listCache[T]) invalidate() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.reset()
}

func (l *listCache[T]) setEnabled(enabled bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.enabled = enabled
	l.reset()
}

func (l *listCache[T]) reset() {
	l.generation++
	clear(l.entries)
}
