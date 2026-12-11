package main

import (
	"encoding/json"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
)

func TestPreparePreservesPublishedEndpointForComposeService(t *testing.T) {
	port, err := network.ParsePort("8080/tcp")
	if err != nil {
		t.Fatal(err)
	}
	old := container.InspectResponse{
		ID: "0123456789ab123456789abc",
		Config: &container.Config{
			Image: "registry.test/web:stable",
			Env:   []string{"APP_MODE=production"},
			Cmd:   []string{"serve", "--port=8080"},
			Labels: map[string]string{
				"com.docker.compose.project": "demo",
				"com.docker.compose.service": "web",
			},
		},
		HostConfig: &container.HostConfig{
			RestartPolicy: container.RestartPolicy{Name: "unless-stopped"},
			PortBindings:  network.PortMap{port: {{}}},
		},
		NetworkSettings: &container.NetworkSettings{
			Ports: network.PortMap{port: {{HostPort: "32910"}}},
			Networks: map[string]*network.EndpointSettings{
				"demo_default": {Aliases: []string{"web", "0123456789ab"}},
			},
		},
	}

	opts, err := prepare(old, image.InspectResponse{}, nil, targetImage{})
	if err != nil {
		t.Fatal(err)
	}
	if opts.Config.Image != old.Config.Image || !slices.Equal(opts.Config.Cmd, old.Config.Cmd) ||
		!slices.Equal(opts.Config.Env, old.Config.Env) {
		t.Fatalf("lost the service image reference, command, or environment: %+v", opts.Config)
	}
	if opts.Config.Labels["com.docker.compose.project"] != "demo" ||
		opts.Config.Labels["com.docker.compose.service"] != "web" {
		t.Fatalf("lost Compose service identity: %v", opts.Config.Labels)
	}
	if bindings := opts.HostConfig.PortBindings[port]; len(bindings) != 1 || bindings[0].HostPort != "32910" {
		t.Fatalf("lost the published port: %v", bindings)
	}
	if opts.HostConfig.RestartPolicy.Name != "unless-stopped" {
		t.Fatalf("lost restart policy: %v", opts.HostConfig.RestartPolicy)
	}
	endpoint := opts.NetworkingConfig.EndpointsConfig["demo_default"]
	if endpoint == nil || !slices.Equal(endpoint.Aliases, []string{"web"}) {
		t.Fatalf("lost or duplicated the service network alias: %v", endpoint)
	}
}

func TestPrepareRejectsAnAutoRemovingContainerOrAnExtraReplica(t *testing.T) {
	old := container.InspectResponse{
		ID: "web-1",
		Config: &container.Config{Labels: map[string]string{
			"com.docker.compose.project": "demo",
			"com.docker.compose.service": "web",
		}},
		HostConfig:      &container.HostConfig{},
		NetworkSettings: &container.NetworkSettings{},
	}
	t.Run("auto-removing container", func(t *testing.T) {
		candidate := old
		candidate.HostConfig = &container.HostConfig{AutoRemove: true}
		if _, err := prepare(candidate, image.InspectResponse{}, nil, targetImage{}); err == nil {
			t.Fatal("an auto-removing container should not be stopped for replacement")
		}
	})
	t.Run("second Compose replica", func(t *testing.T) {
		replica := old
		replica.ID = "web-2"
		if _, err := prepare(old, image.InspectResponse{}, []container.InspectResponse{old, replica}, targetImage{}); err == nil {
			t.Fatal("a scaled service should not be replaced as a single replica")
		}
	})
}

func TestPrepareRejectsSharedContainerNamespaces(t *testing.T) {
	target := runningService("web", nil)
	target.ID = "0123456789abcdef0123456789abcdef"
	dependent := runningService("sidecar", nil)

	for _, tc := range []struct {
		name string
		host container.HostConfig
	}{
		{name: "network by name", host: container.HostConfig{NetworkMode: "container:/web"}},
		{name: "IPC by full ID", host: container.HostConfig{IpcMode: container.IpcMode("container:" + target.ID)}},
		{name: "PID by short ID", host: container.HostConfig{PidMode: container.PidMode("container:" + target.ID[:12])}},
		{name: "UTS by name", host: container.HostConfig{UTSMode: "container:web"}},
		{name: "volumes by name", host: container.HostConfig{VolumesFrom: []string{"web:ro"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dependent.HostConfig = &tc.host
			if _, err := prepare(target, image.InspectResponse{}, []container.InspectResponse{dependent}, targetImage{}); err == nil {
				t.Fatal("expected to skip replacing the provider container")
			}
			if _, err := prepare(dependent, image.InspectResponse{}, nil, targetImage{}); err == nil {
				t.Fatal("expected to skip replacing the container with shared resources")
			}
		})
	}
}

func TestPrepareRejectsConfigurationItCannotReconstruct(t *testing.T) {
	port, err := network.ParsePort("8080/tcp")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		setup func(*container.InspectResponse)
		want  string
	}{
		{name: "static network address", setup: func(c *container.InspectResponse) {
			c.NetworkSettings.Networks = map[string]*network.EndpointSettings{
				"static": {IPAMConfig: &network.EndpointIPAMConfig{IPv4Address: netip.MustParseAddr("172.28.0.5")}},
			}
		}, want: "cannot stage network static"},
		{name: "published port missing from inspect", setup: func(c *container.InspectResponse) {
			c.HostConfig.PortBindings = network.PortMap{port: {{HostPort: "8080"}}}
		}, want: "cannot determine published port"},
		{name: "random port has not been assigned", setup: func(c *container.InspectResponse) {
			c.NetworkSettings.Ports = network.PortMap{port: {{}}}
		}, want: "cannot determine published port"},
		{name: "Compose one-off task", setup: func(c *container.InspectResponse) {
			c.Config.Labels["com.docker.compose.oneoff"] = "True"
		}, want: "Compose one-off container"},
		{name: "inspect missing network settings", setup: func(c *container.InspectResponse) {
			c.NetworkSettings = nil
		}, want: "incomplete container configuration"},
		{name: "external volume driver", setup: func(c *container.InspectResponse) {
			c.Mounts = []container.MountPoint{{Type: mount.TypeVolume, Name: "archive", Driver: "nfs", Destination: "/data"}}
		}, want: "cannot verify the existing volume name and local driver"},
		{name: "cluster mount", setup: func(c *container.InspectResponse) {
			c.Mounts = []container.MountPoint{{Type: mount.TypeCluster, Name: "archive", Destination: "/data"}}
		}, want: "cannot recreate mount type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := runningService("web", map[string]string{})
			tc.setup(&service)
			if _, err := prepare(service, image.InspectResponse{}, nil, targetImage{}); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("prepare = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestPrepareKeepsExplicitHostnameAndInheritsImageCommand(t *testing.T) {
	service := runningService("0123456789ab0123456789ab", nil)
	service.Config.Hostname = "workers.internal"
	service.Config.Entrypoint = []string{"/entrypoint"}
	service.Config.Cmd = []string{"old-default"}
	var old image.InspectResponse
	if err := json.Unmarshal([]byte(`{"Config":{"Entrypoint":["/entrypoint"],"Cmd":["old-default"]}}`), &old); err != nil {
		t.Fatal(err)
	}
	opts, err := prepare(service, old, nil, targetImage{})
	if err != nil {
		t.Fatal(err)
	}
	if opts.Config.Hostname != "workers.internal" || opts.Config.Cmd != nil || opts.Config.Entrypoint != nil {
		t.Fatal("the replacement should keep the explicit hostname and inherit the new image's command")
	}

	service.Config.Hostname = service.ID[:12]
	service.Config.Cmd = []string{"user-override"}
	opts, err = prepare(service, old, nil, targetImage{})
	if err != nil {
		t.Fatal(err)
	}
	if opts.Config.Hostname != "" || !slices.Equal(opts.Config.Cmd, service.Config.Cmd) {
		t.Fatal("the replacement should get a fresh default hostname and keep its command override")
	}
}
