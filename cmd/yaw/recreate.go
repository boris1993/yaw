package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

func nonce() string {
	var token [16]byte
	rand.Read(token[:])
	return hex.EncodeToString(token[:])
}

func prepare(c container.InspectResponse, old image.InspectResponse, all []container.InspectResponse, target targetImage) (client.ContainerCreateOptions, error) {
	var opts client.ContainerCreateOptions
	if c.Config == nil || c.HostConfig == nil || c.NetworkSettings == nil {
		return opts, errors.New("incomplete container configuration")
	}
	config, host := *c.Config, *c.HostConfig
	config.Labels = maps.Clone(config.Labels)
	if host.AutoRemove || len(host.VolumesFrom) > 0 || sharesContainer(c, "") || len(host.Links) > 0 ||
		config.Labels["com.docker.swarm.service.id"] != "" {
		return opts, errors.New("cannot reliably preserve automatic removal, shared resources, or an orchestrated container")
	}
	if config.Labels["com.docker.compose.oneoff"] != "" && !strings.EqualFold(config.Labels["com.docker.compose.oneoff"], "false") {
		return opts, errors.New("Compose one-off container")
	}
	for _, other := range all {
		if other.ID == c.ID || other.Config == nil {
			continue
		}
		if sharesContainer(other, c.ID) || sharesContainer(other, strings.TrimPrefix(c.Name, "/")) {
			return opts, errors.New("another container shares this container's resources")
		}
		labels := other.Config.Labels
		token := labels[handoffLabel]
		if token != "" && labels[updaterLabel] == "true" && strings.HasPrefix(other.Name, "/yaw-stage-") &&
			other.State != nil && !other.State.Running {
			continue
		}
		if project := config.Labels["com.docker.compose.project"]; project != "" &&
			project == labels["com.docker.compose.project"] &&
			config.Labels["com.docker.compose.service"] == labels["com.docker.compose.service"] &&
			!strings.EqualFold(labels["com.docker.compose.oneoff"], "true") {
			return opts, errors.New("Compose service has multiple containers")
		}
	}
	if len(c.ID) >= 12 && config.Hostname == c.ID[:12] {
		config.Hostname = ""
	}
	if old.Config != nil && slices.Equal(config.Cmd, old.Config.Cmd) &&
		slices.Equal(config.Entrypoint, old.Config.Entrypoint) {
		config.Cmd = nil
		config.Entrypoint = nil
	}
	if err := preserveVolumes(c.Mounts, &host); err != nil {
		return opts, err
	}

	for port, declared := range host.PortBindings {
		if len(declared) > 0 && len(c.NetworkSettings.Ports[port]) == 0 {
			return opts, fmt.Errorf("cannot determine published port %s", port)
		}
	}
	host.PortBindings = maps.Clone(c.NetworkSettings.Ports)
	for port, bindings := range host.PortBindings {
		if len(bindings) == 0 {
			delete(host.PortBindings, port)
		}
		for _, binding := range bindings {
			if binding.HostPort == "" {
				return opts, fmt.Errorf("cannot determine published port %s", port)
			}
		}
	}
	host.PublishAllPorts = false

	endpoints := make(map[string]*network.EndpointSettings)
	for name, endpoint := range c.NetworkSettings.Networks {
		if endpoint == nil || endpoint.IPAMConfig != nil || len(endpoint.Links) > 0 {
			return opts, fmt.Errorf("cannot stage network %s with static or linked configuration", name)
		}
		endpoints[name] = &network.EndpointSettings{
			Aliases: slices.DeleteFunc(slices.Clone(endpoint.Aliases), func(alias string) bool {
				return len(c.ID) >= 12 && alias == c.ID[:12]
			}),
			DriverOpts: maps.Clone(endpoint.DriverOpts),
			GwPriority: endpoint.GwPriority,
		}
	}
	opts = client.ContainerCreateOptions{
		Config: &config, HostConfig: &host, Platform: &target.platform,
		NetworkingConfig: &network.NetworkingConfig{EndpointsConfig: endpoints},
	}
	return opts, nil
}

func sharesContainer(c container.InspectResponse, target string) bool {
	if c.HostConfig == nil {
		return false
	}
	h := c.HostConfig
	utsRef, sharesUTS := strings.CutPrefix(string(h.UTSMode), "container:")
	if target == "" {
		return h.NetworkMode.IsContainer() || h.IpcMode.IsContainer() || h.PidMode.IsContainer() || sharesUTS
	}
	for _, ref := range []string{h.NetworkMode.ConnectedContainer(), h.IpcMode.Container(), h.PidMode.Container(), utsRef} {
		if ref != "" && (strings.TrimPrefix(ref, "/") == target ||
			(len(ref) >= 12 && strings.HasPrefix(target, ref))) {
			return true
		}
	}
	for _, from := range h.VolumesFrom {
		ref, _, _ := strings.Cut(from, ":")
		if strings.TrimPrefix(ref, "/") == target {
			return true
		}
	}
	return false
}

func preserveVolumes(inspected []container.MountPoint, host *container.HostConfig) error {
	volumes := make(map[string]container.MountPoint)
	for _, m := range inspected {
		switch m.Type {
		case mount.TypeVolume:
			if m.Name == "" || m.Destination == "" || m.Driver != "local" {
				return errors.New("cannot verify the existing volume name and local driver")
			}
			volumes[m.Destination] = m
		case mount.TypeBind, mount.TypeTmpfs:
		default:
			return fmt.Errorf("cannot recreate mount type %s", m.Type)
		}
	}
	var binds []string
	for _, bind := range host.Binds {
		parts := strings.Split(bind, ":")
		if len(parts) < 2 || len(parts) > 3 {
			return errors.New("cannot interpret bind mount")
		}
		if _, ok := volumes[path.Clean(parts[1])]; !ok {
			binds = append(binds, bind)
		}
	}
	host.Binds = binds
	var mounts []mount.Mount
	for _, existing := range host.Mounts {
		m, ok := volumes[path.Clean(existing.Target)]
		if !ok {
			mounts = append(mounts, existing)
			continue
		}
		if existing.Type != mount.TypeVolume {
			return errors.New("inconsistent volume mount")
		}
		var options mount.VolumeOptions
		if existing.VolumeOptions != nil {
			options = *existing.VolumeOptions
		}
		options.NoCopy = true
		options.DriverConfig = nil
		existing.VolumeOptions = &options
		existing.Source = m.Name
		existing.ReadOnly = !m.RW
		mounts = append(mounts, existing)
		delete(volumes, path.Clean(existing.Target))
	}
	for _, existing := range volumes {
		mounts = append(mounts, mount.Mount{
			Type: mount.TypeVolume, Source: existing.Name, Target: existing.Destination,
			ReadOnly: !existing.RW, VolumeOptions: &mount.VolumeOptions{NoCopy: true},
		})
	}
	host.Mounts = mounts
	return nil
}

type stagedContainer struct {
	id             string
	hasHealthcheck bool
}

func (u *updater) stage(ctx context.Context, old container.InspectResponse, opts client.ContainerCreateOptions, target targetImage) (stagedContainer, error) {
	if label := opts.Config.Labels["com.docker.compose.image"]; label != "" {
		next, err := u.engine.ImageInspect(ctx, target.pinned)
		if err != nil {
			return stagedContainer{}, fmt.Errorf("inspect pulled image: %w", err)
		}
		if label == old.Image {
			opts.Config.Labels["com.docker.compose.image"] = next.ID
		} else if old.ImageManifestDescriptor != nil && label == old.ImageManifestDescriptor.Digest.String() {
			opts.Config.Labels["com.docker.compose.image"] = target.manifest
		}
	}
	if opts.Name == "" {
		opts.Name = "yaw-stage-" + nonce()
	}
	created, err := u.engine.ContainerCreate(ctx, opts)
	if err != nil {
		return stagedContainer{}, fmt.Errorf("create: %w", err)
	}
	replacement, err := u.inspect(ctx, created.ID)
	if err != nil || !imageMatches(replacement, target) || !mountsMatch(old.Mounts, replacement.Mounts) {
		u.removeStaged(created.ID)
		return stagedContainer{}, errors.New("created container did not match expected image and existing mounts")
	}
	if replacement.Config == nil {
		u.removeStaged(created.ID)
		return stagedContainer{}, errors.New("created container has no configuration")
	}
	health := replacement.Config.Healthcheck
	return stagedContainer{
		id:             created.ID,
		hasHealthcheck: health != nil && len(health.Test) > 0 && health.Test[0] != "NONE",
	}, nil
}

func mountsMatch(old, replacement []container.MountPoint) bool {
	for _, existing := range old {
		if !slices.ContainsFunc(replacement, func(m container.MountPoint) bool {
			if existing.Type != m.Type || existing.Destination != m.Destination || existing.RW != m.RW {
				return false
			}
			if existing.Type == mount.TypeVolume {
				return existing.Name == m.Name
			}
			return existing.Source == m.Source && existing.Propagation == m.Propagation
		}) {
			return false
		}
	}
	return true
}

func (u *updater) removeStaged(id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := u.engine.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true}); err != nil {
		u.log.Warn("could not remove unused candidate", "container_id", id, "error", err)
	}
}

func (u *updater) sameTarget(ctx context.Context, old container.InspectResponse) bool {
	current, err := u.inspect(ctx, old.Name)
	return err == nil && current.ID == old.ID && running(current) &&
		current.State.StartedAt == old.State.StartedAt
}

func (u *updater) replace(ctx context.Context, old container.InspectResponse, opts client.ContainerCreateOptions, target targetImage) error {
	staged, err := u.stage(ctx, old, opts, target)
	if err != nil {
		return err
	}
	id := staged.id
	log := u.log.With("old_container_id", old.ID, "replacement_id", id)
	if !u.sameTarget(ctx, old) {
		u.removeStaged(id)
		log.Info("container skipped", "reason", "target replaced or changed since scan")
		return errTargetChanged
	}

	if _, err := u.engine.ContainerStop(ctx, old.ID, client.ContainerStopOptions{}); err != nil {
		return fmt.Errorf("stop old container; staged container %s: %w", id, err)
	}
	if _, err := u.engine.ContainerRemove(ctx, old.ID, client.ContainerRemoveOptions{}); err != nil {
		return fmt.Errorf("remove old container; staged container %s: %w", id, err)
	}
	if err := u.rename(ctx, id, old.Name); err != nil {
		return fmt.Errorf("rename staged container %s: %w", id, err)
	}
	if _, err := u.engine.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
		return fmt.Errorf("start replacement %s: %w", id, err)
	}
	if err := u.validate(ctx, staged); err != nil {
		return fmt.Errorf("validate replacement %s: %w", id, err)
	}
	log.Info("replacement verified")
	return nil
}

var errTargetChanged = errors.New("target changed before replacement")

func (u *updater) rename(ctx context.Context, id, name string) error {
	_, err := u.engine.ContainerRename(ctx, id, client.ContainerRenameOptions{NewName: strings.TrimPrefix(name, "/")})
	return err
}

func (u *updater) validate(ctx context.Context, staged stagedContainer) error {
	timeout := u.cfg.observation
	phase := "container observation"
	if staged.hasHealthcheck {
		timeout = u.cfg.healthTimeout
		phase = "health check"
	}
	validationCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	deadline, _ := validationCtx.Deadline()
	// Read the final state just before the observation window closes, leaving
	// time for the Docker request without issuing one past the deadline.
	finalProbeAt := deadline.Add(-min(50*time.Millisecond, timeout/2))
	deadlineError := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return fmt.Errorf("%s timed out: %w", phase, context.DeadlineExceeded)
	}

	for {
		if validationCtx.Err() != nil {
			return deadlineError()
		}
		finalProbe := !staged.hasHealthcheck && !time.Now().Before(finalProbeAt)
		c, err := u.inspect(validationCtx, staged.id)
		if validationCtx.Err() != nil {
			return deadlineError()
		}
		if err != nil {
			return err
		}
		if !running(c) || c.RestartCount != 0 {
			return errors.New("container stopped or restarted during validation")
		}
		if staged.hasHealthcheck && c.State.Health != nil {
			switch c.State.Health.Status {
			case container.Healthy:
				return nil
			case container.Unhealthy:
				return errors.New("container is unhealthy")
			}
		}
		if finalProbe {
			<-validationCtx.Done()
			return ctx.Err()
		}
		pause := 500 * time.Millisecond
		if !staged.hasHealthcheck {
			pause = min(pause, time.Until(finalProbeAt))
		}
		if err := delay(validationCtx, pause); err != nil {
			return deadlineError()
		}
	}
}
