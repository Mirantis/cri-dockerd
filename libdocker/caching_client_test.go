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
	"errors"
	"testing"
	"time"

	dockertypes "github.com/docker/docker/api/types"
	dockerbackend "github.com/docker/docker/api/types/backend"
	dockercontainer "github.com/docker/docker/api/types/container"
	dockerevents "github.com/docker/docker/api/types/events"
	dockerfilters "github.com/docker/docker/api/types/filters"
	dockerimagetypes "github.com/docker/docker/api/types/image"
	dockerregistry "github.com/docker/docker/api/types/registry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// countingClient counts list calls and lets tests run code while one is in flight.
type countingClient struct {
	DockerClientInterface
	containerLists int
	imageLists     int
	duringList     func()
	err            error
}

func (c *countingClient) ListContainers(dockercontainer.ListOptions) ([]dockertypes.Container, error) {
	c.containerLists++
	if c.duringList != nil {
		c.duringList()
	}
	return []dockertypes.Container{{ID: "c"}}, c.err
}

func (c *countingClient) ListImages(dockerimagetypes.ListOptions) ([]dockerimagetypes.Summary, error) {
	c.imageLists++
	return []dockerimagetypes.Summary{{ID: "i"}}, c.err
}

func (c *countingClient) CreateContainer(
	dockerbackend.ContainerCreateConfig,
) (*dockercontainer.CreateResponse, error) {
	return nil, c.err
}
func (c *countingClient) StartContainer(string) error               { return c.err }
func (c *countingClient) StopContainer(string, time.Duration) error { return c.err }
func (c *countingClient) UpdateContainerResources(string, dockercontainer.UpdateConfig) error {
	return c.err
}
func (c *countingClient) RemoveContainer(string, dockercontainer.RemoveOptions) error { return c.err }
func (c *countingClient) PullImage(
	string, dockerregistry.AuthConfig, dockerimagetypes.PullOptions,
) error {
	return c.err
}
func (c *countingClient) RemoveImage(
	string, dockerimagetypes.RemoveOptions,
) ([]dockerimagetypes.DeleteResponse, error) {
	return nil, c.err
}

func newTestCachingInterface() (*cachingInterface, *countingClient) {
	client := &countingClient{}
	c := newCachingInterface(client)
	c.setEnabled(true)
	return c, client
}

// list lists containers and images once each.
func list(t *testing.T, c DockerClientInterface) {
	t.Helper()
	containers, err := c.ListContainers(dockercontainer.ListOptions{All: true})
	require.NoError(t, err)
	assert.Equal(t, []dockertypes.Container{{ID: "c"}}, containers)
	images, err := c.ListImages(dockerimagetypes.ListOptions{All: true})
	require.NoError(t, err)
	assert.Equal(t, []dockerimagetypes.Summary{{ID: "i"}}, images)
}

func TestCachingInterfaceReusesLists(t *testing.T) {
	c, client := newTestCachingInterface()
	for i := 0; i < 5; i++ {
		list(t, c)
	}
	assert.Equal(t, 1, client.containerLists)
	assert.Equal(t, 1, client.imageLists)
}

func TestCachingInterfaceSeparatesOptions(t *testing.T) {
	c, client := newTestCachingInterface()
	options := []dockercontainer.ListOptions{
		{},
		{All: true},
		{All: true, Filters: dockerfilters.NewArgs(dockerfilters.Arg("label", "a=1"))},
		{All: true, Filters: dockerfilters.NewArgs(dockerfilters.Arg("label", "a=2"))},
	}
	for i := 0; i < 2; i++ {
		for _, o := range options {
			_, err := c.ListContainers(o)
			require.NoError(t, err)
		}
	}
	assert.Equal(t, len(options), client.containerLists)
}

func TestCachingInterfaceReturnsCopies(t *testing.T) {
	c, _ := newTestCachingInterface()
	for i := 0; i < 3; i++ {
		containers, err := c.ListContainers(dockercontainer.ListOptions{})
		require.NoError(t, err)
		assert.Equal(t, "c", containers[0].ID)
		containers[0].ID = "changed by the caller"
	}
}

func TestCachingInterfaceMaxAge(t *testing.T) {
	c, client := newTestCachingInterface()
	c.containers.maxAge = 0
	c.images.maxAge = 0
	list(t, c)
	list(t, c)
	assert.Equal(t, 2, client.containerLists)
	assert.Equal(t, 2, client.imageLists)
}

func TestCachingInterfaceDoesNotCacheErrors(t *testing.T) {
	c, client := newTestCachingInterface()
	client.err = errors.New("docker is down")
	_, err := c.ListContainers(dockercontainer.ListOptions{All: true})
	require.ErrorIs(t, err, client.err)
	client.err = nil
	list(t, c)
	assert.Equal(t, 2, client.containerLists)
}

func TestCachingInterfaceEvents(t *testing.T) {
	const container, image = dockerevents.ContainerEventType, dockerevents.ImageEventType
	for _, test := range []struct {
		event          dockerevents.Message
		containerLists int
		imageLists     int
	}{
		{dockerevents.Message{Type: container, Action: dockerevents.ActionStart}, 2, 1},
		{dockerevents.Message{Type: container, Action: dockerevents.ActionDie}, 2, 1},
		{dockerevents.Message{Type: container, Action: dockerevents.ActionDestroy}, 2, 1},
		{dockerevents.Message{Type: container, Action: "exec_create: /bin/true"}, 1, 1},
		{dockerevents.Message{Type: container, Action: dockerevents.ActionExecDie}, 1, 1},
		{dockerevents.Message{Type: container, Action: dockerevents.ActionHealthStatusHealthy}, 1, 1},
		{dockerevents.Message{Type: image, Action: dockerevents.ActionTag}, 2, 2},
		{dockerevents.Message{Type: image, Action: dockerevents.ActionDelete}, 2, 2},
	} {
		t.Run(string(test.event.Type)+" "+string(test.event.Action), func(t *testing.T) {
			c, client := newTestCachingInterface()
			list(t, c)
			c.handleEvent(test.event)
			list(t, c)
			assert.Equal(t, test.containerLists, client.containerLists)
			assert.Equal(t, test.imageLists, client.imageLists)
		})
	}
}

func TestCachingInterfaceOwnChanges(t *testing.T) {
	for name, test := range map[string]struct {
		change     func(c DockerClientInterface) error
		imageLists int
	}{
		"create": {func(c DockerClientInterface) error {
			_, err := c.CreateContainer(dockerbackend.ContainerCreateConfig{})
			return err
		}, 1},
		"start": {func(c DockerClientInterface) error { return c.StartContainer("c") }, 1},
		"stop":  {func(c DockerClientInterface) error { return c.StopContainer("c", 0) }, 1},
		"update": {func(c DockerClientInterface) error {
			return c.UpdateContainerResources("c", dockercontainer.UpdateConfig{})
		}, 1},
		"remove": {func(c DockerClientInterface) error {
			return c.RemoveContainer("c", dockercontainer.RemoveOptions{})
		}, 1},
		"pull": {func(c DockerClientInterface) error {
			return c.PullImage("i", dockerregistry.AuthConfig{}, dockerimagetypes.PullOptions{})
		}, 2},
		"remove image": {func(c DockerClientInterface) error {
			_, err := c.RemoveImage("i", dockerimagetypes.RemoveOptions{})
			return err
		}, 2},
	} {
		for _, changeErr := range []error{nil, errors.New("timed out")} {
			t.Run(name, func(t *testing.T) {
				c, client := newTestCachingInterface()
				list(t, c)
				client.err = changeErr
				assert.Equal(t, changeErr, test.change(c))
				client.err = nil
				list(t, c)
				assert.Equal(t, 2, client.containerLists)
				assert.Equal(t, test.imageLists, client.imageLists)
			})
		}
	}
}

// A list that was requested before a change must not be cached after it.
func TestCachingInterfaceChangeDuringList(t *testing.T) {
	c, client := newTestCachingInterface()
	client.duringList = func() {
		client.duringList = nil
		c.handleEvent(dockerevents.Message{
			Type:   dockerevents.ContainerEventType,
			Action: dockerevents.ActionDie,
		})
	}
	for i := 0; i < 3; i++ {
		_, err := c.ListContainers(dockercontainer.ListOptions{})
		require.NoError(t, err)
	}
	assert.Equal(t, 2, client.containerLists)
}

type fakeEventStream struct {
	options  dockerevents.ListOptions
	messages chan dockerevents.Message
	errs     chan error
}

// fakeEventSource hands every subscription to the test.
type fakeEventSource struct {
	streams chan fakeEventStream
	err     error
}

func (s *fakeEventSource) Events(
	_ context.Context,
	options dockerevents.ListOptions,
) (<-chan dockerevents.Message, <-chan error) {
	stream := fakeEventStream{options, make(chan dockerevents.Message), make(chan error, 1)}
	if s.err != nil {
		stream.errs <- s.err
	}
	s.streams <- stream
	return stream.messages, stream.errs
}

func (l *listCache[T]) isEnabled() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.enabled
}

func TestCachingInterfaceFollowsEventStream(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := &countingClient{}
	source := &fakeEventSource{streams: make(chan fakeEventStream)}
	c := NewCachingInterface(ctx, client, source).(*cachingInterface)
	enabled := func() bool { return c.containers.isEnabled() && c.images.isEnabled() }
	disabled := func() bool { return !c.containers.isEnabled() && !c.images.isEnabled() }

	// Nothing is cached before the stream is up.
	list(t, c)
	list(t, c)
	assert.Equal(t, 2, client.containerLists)

	stream := <-source.streams
	assert.NotEmpty(t, stream.options.Since)
	require.Eventually(t, enabled, 5*time.Second, time.Millisecond)
	list(t, c)
	list(t, c)
	assert.Equal(t, 3, client.containerLists)

	// The second send only succeeds once the first event was handled.
	stream.messages <- dockerevents.Message{Type: dockerevents.ImageEventType}
	stream.messages <- dockerevents.Message{Type: dockerevents.NetworkEventType}
	list(t, c)
	list(t, c)
	assert.Equal(t, 4, client.containerLists)
	assert.Equal(t, 4, client.imageLists)

	// Nothing is cached while the stream is down.
	stream.errs <- errors.New("docker restarted")
	require.Eventually(t, disabled, 5*time.Second, time.Millisecond)
	list(t, c)
	list(t, c)
	assert.Equal(t, 6, client.containerLists)

	// Caching resumes with the next stream.
	<-source.streams
	require.Eventually(t, enabled, 5*time.Second, time.Millisecond)
	list(t, c)
	list(t, c)
	assert.Equal(t, 7, client.containerLists)
}

func TestCachingInterfaceFailedSubscription(t *testing.T) {
	c := newCachingInterface(&countingClient{})
	source := &fakeEventSource{
		streams: make(chan fakeEventStream, 1),
		err:     errors.New("connection refused"),
	}
	require.ErrorIs(t, c.watchOnce(context.Background(), source), source.err)
	assert.False(t, c.containers.isEnabled())
	assert.False(t, c.images.isEnabled())
}
