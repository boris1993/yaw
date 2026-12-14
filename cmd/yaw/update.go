package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

type updater struct {
	engine   *client.Client
	registry imageRegistry
	cfg      settings
	log      *slog.Logger
	self     string
	state    string
	// A restarted owner resumes business work once before retrying itself.
	lastRevocation string
}

type targetImage struct {
	remoteImage
	platform ocispec.Platform
}

var errBusy = errors.New("another scan owns the state volume lock")

func (u *updater) run(ctx context.Context) error {
	for {
		pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, err := u.engine.Ping(pingCtx, client.PingOptions{})
		cancel()
		if err == nil {
			break
		}
		u.log.Warn("waiting for Docker Engine", "error", err)
		if err := delay(ctx, time.Second); err != nil {
			return err
		}
	}

	if err := u.identify(ctx); err != nil {
		return err
	}
	if token := os.Getenv(handoffEnv); token != "" {
		if u.cfg.once {
			return errors.New("handoff is valid only in persistent mode")
		}
		if err := u.awaitHandoff(ctx, token); err != nil {
			return err
		}
	}
	waiting := os.Getenv(handoffEnv) != ""
	for {
		err := u.scan(ctx)
		if errors.Is(err, errRetired) {
			// The new owner will stop us after disabling our restart policy.
			<-ctx.Done()
			return ctx.Err()
		}
		if errors.Is(err, errWaiting) || errors.Is(err, errUncertain) || (waiting && errors.Is(err, errBusy)) {
			if errors.Is(err, errUncertain) {
				u.log.Error("handoff recovery pending", "error", err)
			}
			waiting = true
			if err := delay(ctx, 200*time.Millisecond); err != nil {
				return err
			}
			continue
		}
		waiting = false
		if u.cfg.once {
			return err
		}
		if err != nil {
			u.log.Warn("scan ended", "error", err)
		}
		u.log.Info("scheduled next scan", "interval", u.cfg.interval.String())
		if err := delay(ctx, u.cfg.interval); err != nil {
			return err
		}
	}
}

func (u *updater) identify(ctx context.Context) error {
	id, err := os.Hostname()
	if err != nil {
		return err
	}
	if token := os.Getenv(handoffEnv); token != "" {
		filters := make(client.Filters).Add("label", handoffLabel+"="+token)
		// The candidate can execute before the daemon publishes its running state.
		matches, err := u.engine.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: filters})
		if err != nil {
			return errors.New("find self-update candidate failed")
		}
		if len(matches.Items) != 1 {
			return errors.New("cannot identify a unique self-update candidate")
		}
		id = matches.Items[0].ID
	} else if custom := os.Getenv("YAW_CONTAINER"); custom != "" {
		id = custom
	}
	self, err := u.inspect(ctx, id)
	if err != nil {
		return fmt.Errorf("identify this updater container (use its default Docker hostname or set YAW_CONTAINER): %w", err)
	}
	if self.Config == nil || self.Config.Labels[updaterLabel] != "true" {
		return errors.New("this container must have the io.yaw.updater=true label")
	}
	for _, mount := range self.Mounts {
		if string(mount.Type) == "volume" && mount.Name == stateVolume && mount.Driver == "local" && mount.Destination == stateDir && mount.RW {
			u.self = self.ID
			return nil
		}
	}
	return fmt.Errorf("mount the local Docker volume %s at %s", stateVolume, stateDir)
}

func (u *updater) inspect(ctx context.Context, id string) (container.InspectResponse, error) {
	result, err := u.engine.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	return result.Container, err
}

func running(c container.InspectResponse) bool {
	return c.State != nil && c.State.Running && !c.State.Paused && !c.State.Restarting
}

func (u *updater) scan(ctx context.Context) error {
	lock, err := u.lockState()
	if err != nil {
		return err
	}
	defer unlockState(lock)
	skipSelf, err := u.recoverTransfer(ctx)
	if err != nil {
		return err
	}
	u.log.Info("scan started")

	registry := u.registry
	if registry == nil {
		registry = u.registryForScan(ctx)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	list, err := u.engine.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return err
	}
	containers := make([]container.InspectResponse, 0, len(list.Items))
	var failed int
	for _, item := range list.Items {
		c, err := u.inspect(ctx, item.ID)
		if err != nil {
			if !errdefs.IsNotFound(err) {
				u.log.Error("inspect failed", "container", item.ID, "error", err)
				failed++
			}
			continue
		}
		containers = append(containers, c)
	}
	for pass := range 2 {
		for _, c := range containers {
			if err := ctx.Err(); err != nil {
				return err
			}
			self := c.ID == u.self
			if (pass == 0) != self || (self && skipSelf) {
				continue
			}
			err := u.process(ctx, registry, c, containers)
			if errors.Is(err, errWaiting) || errors.Is(err, errUncertain) {
				return err
			}
			if err != nil {
				failed++
				u.log.Error("update failed", "container", c.Name, "container_id", c.ID, "image_id", c.Image, "error", err)
			}
		}
	}
	u.log.Info("scan finished", "containers", len(containers), "failed", failed)
	if failed > 0 {
		return fmt.Errorf("%d container operations failed", failed)
	}
	return nil
}

func (u *updater) registryForScan(ctx context.Context) imageRegistry {
	infoCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	result, err := u.engine.Info(infoCtx, client.InfoOptions{})
	if err != nil {
		if ctx.Err() == nil {
			u.log.Warn("registry mirror discovery failed", "reason", registryErrorReason(err))
		}
		return anonymousRegistry{}
	}
	if result.Info.RegistryConfig == nil {
		return anonymousRegistry{}
	}
	return anonymousRegistry{mirrors: registryMirrors(result.Info.RegistryConfig.Mirrors, u.log)}
}

func (u *updater) process(ctx context.Context, registry imageRegistry, c container.InspectResponse, all []container.InspectResponse) error {
	if c.Config == nil {
		return errors.New("inspect: container configuration missing")
	}
	log := u.log.With("container", c.Name, "container_id", c.ID, "image", c.Config.Image, "image_id", c.Image)
	labels := c.Config.Labels
	switch {
	case !running(c):
		log.Info("container skipped", "reason", "not running")
		return nil
	case labels[updaterLabel] == "true" && (c.ID != u.self || u.cfg.once):
		log.Info("container skipped", "reason", "updater instance")
		return nil
	case strings.EqualFold(labels[enableLabel], "false") ||
		(u.cfg.labelOnly && !strings.EqualFold(labels[enableLabel], "true")):
		log.Info("container skipped", "reason", "enable label")
		return nil
	}
	tag, err := imageTag(c.Config.Image)
	if errors.Is(err, errPinned) {
		log.Info("container skipped", "reason", err.Error())
		return nil
	}
	if err != nil {
		return fmt.Errorf("image reference: %w", err)
	}
	image, err := u.engine.ImageInspect(ctx, c.Image)
	if err != nil {
		return fmt.Errorf("inspect running image: %w", err)
	}
	platform := ocispec.Platform{OS: image.Os, Architecture: image.Architecture, Variant: image.Variant, OSVersion: image.OsVersion}
	if c.ImageManifestDescriptor != nil && c.ImageManifestDescriptor.Platform != nil {
		platform = *c.ImageManifestDescriptor.Platform
	}
	if platform.OS == "" || platform.Architecture == "" {
		return errors.New("inspect running image: unknown platform")
	}
	checkCtx, cancel := context.WithTimeout(ctx, time.Minute)
	resolved, err := registry.resolve(checkCtx, tag, platform)
	cancel()
	if err != nil {
		return fmt.Errorf("registry check: %w", err)
	}
	target := targetImage{remoteImage: resolved, platform: platform}
	if imageMatches(c, target) {
		log.Info("image checked", "result", "current")
		return nil
	}
	log = log.With("candidate_manifest", resolved.manifest, "candidate_config", resolved.config)
	if strings.EqualFold(labels[monitorLabel], "true") {
		log.Info("image checked", "result", "update available", "monitor_only", true)
		return nil
	}

	creation, err := prepare(c, image.InspectResponse, all, target)
	if err != nil {
		log.Info("container skipped", "reason", err.Error())
		return nil
	}
	log.Info("starting update")
	if err := u.pull(ctx, target, c.Config.Image); err != nil {
		return fmt.Errorf("pull: %w", err)
	}
	if c.ID == u.self {
		err = u.selfUpdate(ctx, c, creation, target)
	} else {
		err = u.replace(ctx, c, creation, target)
	}
	if errors.Is(err, errTargetChanged) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("candidate %s: %w", resolved.manifest, err)
	}
	log.Info("update complete")
	return nil
}

func imageMatches(c container.InspectResponse, target targetImage) bool {
	if descriptor := c.ImageManifestDescriptor; descriptor != nil && descriptor.Digest != "" {
		return descriptor.Digest.String() == target.manifest
	}
	return c.Image == target.config
}

func (u *updater) pull(ctx context.Context, target targetImage, original string) error {
	pullCtx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	stream, err := u.engine.ImagePull(pullCtx, target.pinned, client.ImagePullOptions{Platforms: []ocispec.Platform{target.platform}})
	if err != nil {
		return err
	}
	defer stream.Close()
	if err := stream.Wait(pullCtx); err != nil {
		return err
	}
	_, err = u.engine.ImageTag(pullCtx, client.ImageTagOptions{Source: target.pinned, Target: original})
	return err
}
