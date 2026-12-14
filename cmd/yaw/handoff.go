package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"golang.org/x/sys/unix"
)

const handoffTimeout = time.Minute

type handoff struct {
	Token string
	From  string
	To    string
	Until time.Time
}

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

func (u *updater) readGrant() (handoff, error) {
	var grant handoff
	raw, err := os.ReadFile(u.statePath("handoff.json"))
	if errors.Is(err, os.ErrNotExist) {
		return grant, nil
	}
	if err != nil {
		return grant, err
	}
	err = json.Unmarshal(raw, &grant)
	return grant, err
}

func (u *updater) active(token, id string) bool {
	content, err := os.ReadFile(u.statePath("active-" + token))
	return err == nil && string(content) == id
}

func (u *updater) awaitHandoff(ctx context.Context, token string) error {
	decoded, err := hex.DecodeString(token)
	if err != nil || len(decoded) != 16 {
		return errors.New("invalid self-update token")
	}
	if u.active(token, u.self) {
		return nil
	}
	if err := u.writeState("ready-"+token, []byte(u.self)); err != nil {
		return fmt.Errorf("publish candidate readiness: %w", err)
	}
	deadline, cancel := context.WithTimeout(ctx, 2*handoffTimeout)
	defer cancel()
	for {
		grant, err := u.readGrant()
		if err != nil {
			return err
		}
		if grant.Token == token && grant.To == u.self && time.Now().Before(grant.Until) {
			return nil
		}
		if err := delay(deadline, 200*time.Millisecond); err != nil {
			return fmt.Errorf("wait for update handoff: %w", err)
		}
	}
}

func (u *updater) claimHandoff(ctx context.Context) error {
	grant, err := u.readGrant()
	if err != nil {
		return fmt.Errorf("read update handoff: %w", err)
	}
	token := os.Getenv(handoffEnv)
	if grant.To == "" || time.Now().After(grant.Until) {
		if token != "" && !u.active(token, u.self) {
			return errors.New("this candidate did not receive an active handoff")
		}
		return nil
	}
	if grant.To != u.self || grant.Token != token {
		return errBusy
	}
	if err := u.writeState("active-"+token, []byte(u.self)); err != nil {
		return err
	}
	if err := os.Remove(u.statePath("handoff.json")); err != nil {
		return err
	}
	_ = os.Remove(u.statePath("ready-" + token))
	u.removeStaged(grant.From)
	u.log.Info("self-update handoff accepted", "previous_container", grant.From, "container_id", u.self)
	return ctx.Err()
}

func (u *updater) selfUpdate(ctx context.Context, old container.InspectResponse, opts client.ContainerCreateOptions, target targetImage) error {
	if len(opts.HostConfig.PortBindings) > 0 {
		return errors.New("self-update cannot stage a second instance on the same published ports")
	}
	token := nonce()
	opts.Config.Env = slices.DeleteFunc(slices.Clone(opts.Config.Env), func(value string) bool {
		return strings.HasPrefix(value, handoffEnv+"=")
	})
	opts.Config.Env = append(opts.Config.Env, handoffEnv+"="+token)
	opts.Config.Labels[handoffLabel] = token
	opts.Name = "yaw-stage-" + token
	restart := opts.HostConfig.RestartPolicy
	never := container.RestartPolicy{Name: "no"}
	opts.HostConfig.RestartPolicy = never

	staged, err := u.stage(ctx, old, opts, target)
	if err != nil {
		return err
	}
	id := staged.id
	swappedOld, swappedCandidate, disabledOld := false, false, false
	success := false
	defer func() {
		if success {
			return
		}
		_ = os.Remove(u.statePath("ready-" + token))
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := u.engine.ContainerUpdate(cleanup, id, client.ContainerUpdateOptions{RestartPolicy: &never}); err != nil {
			u.log.Error("could not disable failed candidate restart policy", "container_id", id, "error", err)
		}
		stopTimeout := 2
		if _, err := u.engine.ContainerStop(cleanup, id, client.ContainerStopOptions{Timeout: &stopTimeout}); err != nil {
			u.log.Error("could not stop failed candidate", "container_id", id, "error", err)
		}
		if swappedCandidate {
			if err := u.rename(cleanup, id, opts.Name); err != nil {
				u.log.Error("could not restore candidate staging name", "container_id", id, "error", err)
			}
		}
		if swappedOld {
			if err := u.rename(cleanup, old.ID, old.Name); err != nil {
				u.log.Error("could not restore updater name", "error", err)
			}
		}
		if disabledOld {
			if _, err := u.engine.ContainerUpdate(cleanup, old.ID, client.ContainerUpdateOptions{RestartPolicy: &restart}); err != nil {
				u.log.Error("could not restore updater restart policy", "error", err)
			}
		}
	}()

	if _, err := u.engine.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
		return fmt.Errorf("start candidate %s: %w", id, err)
	}
	deadline, cancel := context.WithTimeout(ctx, handoffTimeout)
	defer cancel()
	for {
		candidate, err := u.inspect(deadline, id)
		if err != nil {
			return fmt.Errorf("inspect candidate %s: %w", id, err)
		}
		if !running(candidate) || candidate.RestartCount > 0 {
			if candidate.State == nil {
				return fmt.Errorf("candidate %s has no runtime state", id)
			}
			return fmt.Errorf("candidate %s exited before readiness (status %s, exit %d)", id, candidate.State.Status, candidate.State.ExitCode)
		}
		marker, err := os.ReadFile(u.statePath("ready-" + token))
		if err == nil && string(marker) == id {
			break
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := delay(deadline, 200*time.Millisecond); err != nil {
			return fmt.Errorf("readiness for candidate %s: %w", id, err)
		}
	}
	if !u.sameTarget(ctx, old) {
		return errTargetChanged
	}
	if err := u.rename(ctx, old.ID, "yaw-retired-"+token); err != nil {
		return fmt.Errorf("reserve updater name: %w", err)
	}
	swappedOld = true
	if err := u.rename(ctx, id, old.Name); err != nil {
		return fmt.Errorf("name candidate: %w", err)
	}
	swappedCandidate = true
	if _, err := u.engine.ContainerUpdate(ctx, id, client.ContainerUpdateOptions{RestartPolicy: &restart}); err != nil {
		return fmt.Errorf("set candidate restart policy: %w", err)
	}
	if _, err := u.engine.ContainerUpdate(ctx, old.ID, client.ContainerUpdateOptions{RestartPolicy: &never}); err != nil {
		return fmt.Errorf("disable old restart policy: %w", err)
	}
	disabledOld = true

	grant := handoff{Token: token, From: old.ID, To: id, Until: time.Now().Add(handoffTimeout)}
	raw, err := json.Marshal(grant)
	if err != nil {
		return err
	}
	if err := u.writeState("handoff.json", raw); err != nil {
		return fmt.Errorf("grant the scan to candidate: %w", err)
	}
	success = true
	u.log.Info("self-update handed off", "candidate_id", id, "old_container_id", old.ID)
	return errHandedOff
}
