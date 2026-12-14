package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"golang.org/x/sys/unix"
)

const handoffTimeout = time.Minute

func (u *updater) lockState() (*os.File, error) {
	lock, err := os.OpenFile(u.statePath("scan.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("open scan lock: %w", err)
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		lock.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, errBusy
		}
		return nil, fmt.Errorf("lock scan: %w", err)
	}
	return lock, nil
}

func unlockState(lock *os.File) {
	_ = lock.Close()
}

func (u *updater) statePath(name string) string {
	return filepath.Join(u.state, name)
}

func (u *updater) writeState(name string, raw []byte) error {
	temp, err := os.CreateTemp(u.state, ".state-")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	_, writeErr := temp.Write(raw)
	if writeErr == nil {
		writeErr = temp.Sync()
	}
	closeErr := temp.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return err
	}
	if err := os.Rename(temp.Name(), u.statePath(name)); err != nil {
		return err
	}
	dir, err := os.Open(u.state)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

var (
	errWaiting   = errors.New("waiting for handoff")
	errRetired   = errors.New("updater retired")
	errUncertain = errors.New("cannot confirm handoff state")
)

func (u *updater) awaitHandoff(ctx context.Context, token string) error {
	if !validToken(token) {
		return errors.New("invalid self-update token")
	}
	deadline, cancel := context.WithTimeout(ctx, 2*handoffTimeout)
	defer cancel()
	announced := false
	for {
		h, err := u.loadTransfer()
		if err != nil {
			return err
		}
		if h.Owners[u.self] == token {
			return nil
		}
		if h.Token != token || (h.To != "" && h.To != u.self) || h.Phase == revoked {
			return errors.New("candidate has no matching handoff")
		}
		if h.Phase != preparing {
			if h.Phase == granted && !time.Now().Before(h.Until) {
				return errors.New("handoff expired")
			}
			return nil
		}
		if !announced {
			if err := u.writeState("ready-"+token, []byte(u.self)); err != nil {
				return errors.New("publish candidate readiness failed")
			}
			announced = true
		}
		if err := delay(deadline, 200*time.Millisecond); err != nil {
			return fmt.Errorf("wait for update handoff: %w", err)
		}
	}
}

func (u *updater) selfUpdate(ctx context.Context, old container.InspectResponse, opts client.ContainerCreateOptions, target targetImage) error {
	if len(opts.HostConfig.PortBindings) > 0 {
		return errors.New("cannot stage updater with published ports")
	}
	previous, err := u.loadTransfer()
	if err != nil {
		return err
	}
	h := transfer{From: old.ID, Name: old.Name, Token: nonce(), Restart: old.HostConfig.RestartPolicy, Owners: previous.Owners}
	if err := u.transition(&h, preparing); err != nil {
		return fmt.Errorf("%w: %v", errUncertain, err)
	}
	if err := u.prepareCandidate(ctx, &h, old, opts, target); err != nil {
		if revokeErr := u.revoke(&h); revokeErr != nil {
			return revokeErr
		}
		return err
	}
	h.Until = time.Now().Add(handoffTimeout)
	if err := u.transition(&h, granted); err != nil {
		return fmt.Errorf("%w: %v", errUncertain, err)
	}
	return errWaiting
}

func (u *updater) prepareCandidate(ctx context.Context, h *transfer, old container.InspectResponse, opts client.ContainerCreateOptions, target targetImage) error {
	opts.Config.Env = slices.DeleteFunc(slices.Clone(opts.Config.Env), func(value string) bool { return strings.HasPrefix(value, handoffEnv+"=") })
	opts.Config.Env = append(opts.Config.Env, handoffEnv+"="+h.Token)
	opts.Config.Labels[handoffLabel] = h.Token
	opts.Name = "yaw-stage-" + nonce()
	opts.HostConfig.RestartPolicy = container.RestartPolicy{Name: "no"}
	staged, err := u.stage(ctx, old, opts, target)
	if err != nil {
		return err
	}
	h.To = staged.id
	if _, err := u.engine.ContainerStart(ctx, h.To, client.ContainerStartOptions{}); err != nil {
		return fmt.Errorf("start candidate %s: %w", h.To, err)
	}
	deadline, cancel := context.WithTimeout(ctx, handoffTimeout)
	defer cancel()
	for {
		c, err := u.inspect(deadline, h.To)
		if err != nil {
			return fmt.Errorf("inspect candidate: %w", err)
		}
		if !running(c) || c.RestartCount != 0 {
			return errors.New("candidate exited before readiness")
		}
		marker, err := os.ReadFile(u.statePath("ready-" + h.Token))
		if err == nil && string(marker) == h.To {
			break
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return errors.New("read candidate readiness failed")
		}
		if err := delay(deadline, 200*time.Millisecond); err != nil {
			return fmt.Errorf("candidate readiness: %w", err)
		}
	}
	if !u.sameTarget(ctx, old) {
		return errTargetChanged
	}
	return nil
}

// An interrupted create may have reached Docker before the ID was recorded.
func (u *updater) findCandidate(ctx context.Context, h *transfer) error {
	filters := make(client.Filters).Add("label", handoffLabel+"="+h.Token)
	matches, err := u.engine.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: filters})
	if err != nil {
		return errors.New("candidate discovery failed")
	}
	switch len(matches.Items) {
	case 0:
	case 1:
		h.To = matches.Items[0].ID
	default:
		return errors.New("ambiguous candidate identity")
	}
	return nil
}

func (u *updater) revoke(h *transfer) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if h.To == "" {
		if err := u.findCandidate(ctx, h); err != nil {
			return fmt.Errorf("%w: %v", errUncertain, err)
		}
	}
	if err := u.transition(h, revoked); err != nil {
		return fmt.Errorf("%w: %v", errUncertain, err)
	}
	u.cleanupCandidate(ctx, *h)
	u.lastRevocation = h.Token
	return nil
}

func (u *updater) cleanupCandidate(ctx context.Context, h transfer) bool {
	_ = os.Remove(u.statePath("ready-" + h.Token))
	if h.To == "" {
		return true
	}
	if err := u.retire(ctx, h.To, h.Token); err != nil {
		u.log.Warn("candidate cleanup pending", "candidate_id", h.To, "error", err)
		return false
	}
	return true
}

// Re-read Docker state after each operation, including ambiguous transport errors.
func (u *updater) ensurePolicy(ctx context.Context, c container.InspectResponse, policy container.RestartPolicy) error {
	if c.HostConfig == nil {
		return errors.New("missing restart policy")
	}
	if c.HostConfig.RestartPolicy == policy {
		return nil
	}
	_, err := u.engine.ContainerUpdate(ctx, c.ID, client.ContainerUpdateOptions{RestartPolicy: &policy})
	current, inspectErr := u.inspect(ctx, c.ID)
	if inspectErr != nil || current.HostConfig == nil || current.HostConfig.RestartPolicy != policy {
		return errors.Join(errors.New("restart policy not confirmed"), err, inspectErr)
	}
	return nil
}

func (u *updater) retire(ctx context.Context, id, token string) error {
	c, err := u.inspect(ctx, id)
	if errdefs.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if c.ID != id || c.Config == nil || c.Config.Labels[updaterLabel] != "true" || c.Config.Labels[handoffLabel] != token || id == u.self {
		return errors.New("refusing to retire unverified updater")
	}
	if err := u.ensurePolicy(ctx, c, container.RestartPolicy{Name: "no"}); err != nil {
		return err
	}
	if c.State != nil && c.State.Running {
		seconds := 2
		if _, err := u.engine.ContainerStop(ctx, id, client.ContainerStopOptions{Timeout: &seconds}); err != nil {
			current, check := u.inspect(ctx, id)
			if errdefs.IsNotFound(check) {
				return nil
			}
			if check != nil || current.State == nil || current.State.Running {
				return err
			}
		}
	}
	_, removeErr := u.engine.ContainerRemove(ctx, id, client.ContainerRemoveOptions{})
	_, err = u.inspect(ctx, id)
	if !errdefs.IsNotFound(err) {
		return errors.Join(errors.New("updater removal not confirmed"), removeErr, err)
	}
	return nil
}

func (u *updater) claim(ctx context.Context, h *transfer) error {
	c, err := u.inspect(ctx, h.To)
	if err != nil {
		return err
	}
	if c.ID != h.To || !running(c) || c.Config == nil || c.Config.Labels[handoffLabel] != h.Token || c.Config.Labels[updaterLabel] != "true" {
		return errors.New("candidate identity or state changed")
	}
	if err := u.ensurePolicy(ctx, c, h.Restart); err != nil {
		return err
	}
	if !time.Now().Before(h.Until) {
		return errors.New("handoff expired")
	}
	if err := u.transition(h, claimed); err != nil {
		return fmt.Errorf("%w: %v", errUncertain, err)
	}
	return nil
}

func (u *updater) finish(ctx context.Context, h *transfer) error {
	if err := u.retire(ctx, h.From, h.Owners[h.From]); err != nil {
		return err
	}
	c, err := u.inspect(ctx, h.To)
	if err != nil {
		return err
	}
	if c.Name != h.Name {
		renameErr := u.rename(ctx, h.To, h.Name)
		current, err := u.inspect(ctx, h.To)
		if err != nil || current.Name != h.Name {
			return errors.Join(errors.New("updater name not confirmed"), renameErr, err)
		}
	}
	h.Owners = maps.Clone(h.Owners)
	if h.Owners == nil {
		h.Owners = make(map[string]string)
	}
	delete(h.Owners, h.From)
	h.Owners[h.To] = h.Token
	if err := u.transition(h, completed); err != nil {
		return err
	}
	_ = os.Remove(u.statePath("ready-" + h.Token))
	u.log.Info("self-update handoff accepted", "previous_container", h.From, "container_id", h.To)
	return nil
}

// Called under scan.lock before any inventory request. A recovery scan skips
// self-update so a failed candidate cannot immediately trigger another attempt.
func (u *updater) recoverTransfer(ctx context.Context) (skipSelf bool, err error) {
	h, err := u.loadTransfer()
	if err != nil {
		return false, err
	}
	token := os.Getenv(handoffEnv)
	candidate := h.To == u.self && token != "" && token == h.Token
	if token != "" && !candidate && h.Owners[u.self] != token {
		return false, errors.New("candidate has no active handoff")
	}
	switch h.Phase {
	case preparing, granted:
		if h.Phase == granted && time.Now().Before(h.Until) {
			if candidate {
				deadline, cancel := context.WithDeadline(ctx, h.Until)
				defer cancel()
				if err := u.claim(deadline, &h); err != nil {
					return false, err
				}
				return false, u.finishOrRetry(ctx, &h)
			}
			if h.From == u.self {
				return false, errWaiting
			}
			return false, errBusy
		}
		if candidate {
			return false, errors.New("candidate has no active handoff")
		}
		if h.From != u.self {
			old, err := u.inspect(ctx, h.From)
			if err != nil && !errdefs.IsNotFound(err) {
				return false, err
			}
			if running(old) {
				return false, errBusy
			}
			if u.cfg.once {
				return true, nil
			}
		}
		if err := u.revoke(&h); err != nil {
			return false, err
		}
		u.log.Warn("resuming scan after interrupted self-update", "previous_container", h.From)
		return true, nil
	case claimed:
		if h.From == u.self {
			return false, errRetired
		}
		if !candidate {
			return false, errBusy
		}
		return false, u.finishOrRetry(ctx, &h)
	case completed:
		if h.From == u.self {
			return false, errRetired
		}
	case revoked:
		if candidate {
			return false, errors.New("candidate handoff revoked")
		}
		if !u.cfg.once {
			deadline, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			if h.To == "" {
				if err := u.findCandidate(deadline, &h); err != nil {
					u.log.Warn("candidate discovery pending", "error", err)
					return true, nil
				}
			}
			clean := u.cleanupCandidate(deadline, h)
			resume := h.From == u.self && u.lastRevocation != h.Token
			u.lastRevocation = h.Token
			return resume || !clean, nil
		}
	}
	return false, nil
}

func (u *updater) finishOrRetry(ctx context.Context, h *transfer) error {
	deadline, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := u.finish(deadline, h); err != nil {
		u.log.Warn("handoff cleanup pending", "container_id", u.self, "error", err)
		return errWaiting
	}
	return nil
}
