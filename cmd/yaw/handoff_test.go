package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
)

// A small Docker fixture keeps observable state across retries and restarts.
type handoffEngine struct {
	app        *updater
	containers map[string]container.InspectResponse
	actions    []string
	fail       string
	scans      int
	candidate  string
}

func newHandoffEngine(t *testing.T) *handoffEngine {
	t.Helper()
	t.Setenv(handoffEnv, "")
	old := updaterService("yaw")
	old.HostConfig.RestartPolicy.Name = "unless-stopped"
	e := &handoffEngine{containers: map[string]container.InspectResponse{old.ID: old}, candidate: "candidate"}
	e.app, _ = apiTestUpdater(t, func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/v1.56")
		switch path {
		case "/info":
			fmt.Fprint(w, `{}`)
			return
		case "/containers/json":
			if r.URL.Query().Get("filters") != "" {
				var matches []container.InspectResponse
				for _, c := range e.containers {
					if token := c.Config.Labels[handoffLabel]; token != "" && strings.Contains(r.URL.Query().Get("filters"), token) {
						matches = append(matches, c)
					}
				}
				writeContainerList(t, w, matches...)
			} else {
				e.scans++
				writeContainerList(t, w)
			}
			return
		case "/containers/create":
			c := updaterService(e.candidate)
			if err := json.NewDecoder(r.Body).Decode(c.Config); err != nil {
				t.Fatal(err)
			}
			token := c.Config.Labels[handoffLabel]
			if token == "" || !slices.Contains(c.Config.Env, handoffEnv+"="+token) {
				t.Fatal("missing matching handoff identity")
			}
			c.Name = "/" + r.URL.Query().Get("name")
			c.Image = "sha256:updated"
			c.State.Running = false
			c.HostConfig.RestartPolicy.Name = "no"
			e.containers[c.ID] = c
			w.WriteHeader(http.StatusCreated)
			writeEngineJSON(t, w, map[string]string{"Id": c.ID})
			return
		}
		parts := strings.Split(strings.TrimPrefix(path, "/containers/"), "/")
		id := parts[0]
		c, ok := e.containers[id]
		if !ok {
			for _, other := range e.containers {
				if other.Name == "/"+id {
					c = other
					ok = true
					break
				}
			}
		}
		if !ok {
			http.Error(w, `{"message":"missing"}`, 404)
			return
		}
		if r.Method == "DELETE" {
			if c.State.Running || c.HostConfig.RestartPolicy.Name != "no" {
				t.Fatal("removed updater before stopping it")
			}
			e.actions = append(e.actions, "remove "+id)
			delete(e.containers, id)
			w.WriteHeader(204)
			return
		}
		switch parts[1] {
		case "json":
			writeEngineJSON(t, w, c)
		case "start":
			e.actions = append(e.actions, "start "+id)
			c.State.Running = e.fail != "readiness"
			if c.State.Running {
				if err := e.app.writeState("ready-"+c.Config.Labels[handoffLabel], []byte(id)); err != nil {
					t.Fatal(err)
				}
			}
			w.WriteHeader(204)
		case "update":
			var change struct{ RestartPolicy container.RestartPolicy }
			if err := json.NewDecoder(r.Body).Decode(&change); err != nil {
				t.Fatal(err)
			}
			e.actions = append(e.actions, "policy "+id+" "+string(change.RestartPolicy.Name))
			if e.fail == "policy" && id == "yaw" {
				http.Error(w, "denied", 500)
				return
			}
			c.HostConfig.RestartPolicy = change.RestartPolicy
			if e.fail == "lost response" {
				http.Error(w, "timeout", 500)
				return
			}
			fmt.Fprint(w, `{"Warnings":[]}`)
		case "stop":
			if e.fail == "stop" {
				http.Error(w, "unavailable", 500)
				return
			}
			e.actions = append(e.actions, "stop "+id)
			c.State.Running = false
			w.WriteHeader(204)
		case "rename":
			e.actions = append(e.actions, "rename "+id)
			if e.fail == "rename" {
				http.Error(w, "name occupied", 409)
				return
			}
			c.Name = "/" + r.URL.Query().Get("name")
			e.containers[id] = c
			w.WriteHeader(204)
		default:
			t.Fatalf("unexpected route %s", path)
		}
	})
	return e
}

func (e *handoffEngine) grant(t *testing.T) transfer {
	t.Helper()
	old := e.containers[e.app.self]
	target := targetImage{remoteImage: remoteImage{config: "sha256:updated"}}
	opts, err := prepare(old, image.InspectResponse{}, nil, target)
	if err != nil {
		t.Fatal(err)
	}
	err = e.app.selfUpdate(t.Context(), old, opts, target)
	if e.fail == "readiness" {
		if err == nil || errors.Is(err, errWaiting) {
			t.Fatal("exited candidate received grant")
		}
	} else if !errors.Is(err, errWaiting) {
		t.Fatalf("grant: %v", err)
	}
	h, err := e.app.loadTransfer()
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestSelfUpdateTransfersScanOwnership(t *testing.T) {
	for _, fail := range []string{"", "readiness", "rename", "policy", "lost response"} {
		t.Run("failure="+fail, func(t *testing.T) {
			e := newHandoffEngine(t)
			e.fail = fail
			h := e.grant(t)
			if fail == "readiness" {
				if h.Phase != revoked || len(e.containers) != 1 {
					t.Fatal("failed candidate not revoked and removed")
				}
				return
			}
			if !slices.Equal(e.actions, []string{"start candidate"}) || h.Phase != granted {
				t.Fatal("old updater modified before claim")
			}
			if err := e.app.scan(t.Context()); !errors.Is(err, errWaiting) {
				t.Fatalf("old updater did not wait: %v", err)
			}
			e.app.self = "one-shot"
			e.app.cfg.once = true
			if err := e.app.scan(t.Context()); !errors.Is(err, errBusy) || e.scans != 0 {
				t.Fatalf("overlapping scan: %v", err)
			}
			e.app.cfg.once = false
			e.app.self = h.To
			t.Setenv(handoffEnv, h.Token)
			if err := e.app.awaitHandoff(t.Context(), h.Token); err != nil {
				t.Fatal(err)
			}
			if fail == "rename" || fail == "policy" {
				if err := e.app.scan(t.Context()); !errors.Is(err, errWaiting) || e.scans != 0 {
					t.Fatalf("incomplete takeover: %v", err)
				}
				saved, err := e.app.loadTransfer()
				if err != nil || saved.Phase != claimed {
					t.Fatal("lost irreversible claim")
				}
				e.fail = ""
			}
			if err := e.app.scan(t.Context()); err != nil {
				t.Fatal(err)
			}
			saved, err := e.app.loadTransfer()
			if err != nil || saved.Phase != completed || e.scans != 1 || len(e.containers) != 1 || e.containers[h.To].Name != "/yaw" || e.containers[h.To].HostConfig.RestartPolicy != h.Restart {
				t.Fatal("takeover incomplete")
			}
			if err := e.app.awaitHandoff(t.Context(), h.Token); err != nil {
				t.Fatalf("restarted owner: %v", err)
			}
			if fail == "" {
				want := []string{"start candidate", "policy candidate unless-stopped", "policy yaw no", "stop yaw", "remove yaw", "rename candidate"}
				if !slices.Equal(e.actions, want) {
					t.Fatalf("actions: %v", e.actions)
				}
				e.candidate = "next"
				next := e.grant(t)
				e.app.self = next.To
				t.Setenv(handoffEnv, next.Token)
				if err := e.app.scan(t.Context()); err != nil || len(e.containers) != 1 || e.containers[next.To].Name != "/yaw" {
					t.Fatalf("second generation: %v", err)
				}
			}
		})
	}
}

func TestExpiredHandoffDoesNotBlockAnotherUpdater(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newHandoffEngine(t)
		h := e.grant(t)
		e.containers[h.To].State.Running = false
		time.Sleep(handoffTimeout)
		e.app.self = "other"
		if err := e.app.scan(t.Context()); !errors.Is(err, errBusy) {
			t.Fatalf("stole old updater's recovery: %v", err)
		}
		e.app.self = h.From
		if err := e.app.scan(t.Context()); err != nil || e.scans != 1 || len(e.containers) != 1 {
			t.Fatalf("recovery: %v", err)
		}
		e.app.self = h.To
		t.Setenv(handoffEnv, h.Token)
		if err := e.app.scan(t.Context()); err == nil || e.scans != 1 {
			t.Fatal("late candidate entered scan")
		}
	})
}

func TestInterruptedPreparationFindsOnlyMatchingCandidate(t *testing.T) {
	for _, scenario := range []string{"before create", "after create", "ambiguous identity", "cleanup unavailable"} {
		t.Run(scenario, func(t *testing.T) {
			e := newHandoffEngine(t)
			h := transfer{From: "yaw", Name: "/yaw", Token: nonce()}
			if err := e.app.transition(&h, preparing); err != nil {
				t.Fatal(err)
			}
			if scenario != "before create" {
				c := updaterService("staged")
				c.Config.Labels[handoffLabel] = h.Token
				c.Name = "/yaw-stage-test"
				c.HostConfig.RestartPolicy.Name = "no"
				e.containers[c.ID] = c
				if scenario == "ambiguous identity" {
					c.ID = "duplicate"
					e.containers[c.ID] = c
				}
				if scenario == "cleanup unavailable" {
					e.fail = "stop"
				}
			}
			err := e.app.scan(t.Context())
			if scenario == "ambiguous identity" {
				if err == nil || len(e.actions) != 0 || e.scans != 0 {
					t.Fatal("changed ambiguous targets")
				}
				return
			}
			if err != nil || e.scans != 1 {
				t.Fatalf("failed to resume business scan: %v", err)
			}
			if scenario == "cleanup unavailable" {
				if len(e.containers) != 2 {
					t.Fatal("deleted running candidate")
				}
				e.fail = ""
				if err := e.app.scan(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			if len(e.containers) != 1 || !running(e.containers["yaw"]) {
				t.Fatal("recovery did not preserve original updater")
			}
		})
	}
}

func TestClaimIsIrreversibleAcrossRestarts(t *testing.T) {
	e := newHandoffEngine(t)
	h := e.grant(t)
	e.fail = "policy"
	e.app.self = h.To
	t.Setenv(handoffEnv, h.Token)
	if err := e.app.scan(t.Context()); !errors.Is(err, errWaiting) {
		t.Fatal(err)
	}
	t.Setenv(handoffEnv, "")
	e.app.self = h.From
	if err := e.app.scan(t.Context()); !errors.Is(err, errRetired) {
		t.Fatalf("old owner was not fenced: %v", err)
	}
	e.app.self = "other"
	if err := e.app.scan(t.Context()); !errors.Is(err, errBusy) {
		t.Fatalf("other updater entered takeover: %v", err)
	}
	e.app.self = h.To
	t.Setenv(handoffEnv, h.Token)
	e.fail = ""
	if err := e.app.awaitHandoff(t.Context(), h.Token); err != nil {
		t.Fatal(err)
	}
	if err := e.app.scan(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := e.app.scan(t.Context()); err != nil || e.scans != 2 {
		t.Fatalf("promoted owner cannot scan again: %v", err)
	}
}

func TestExpiredGrantWithoutRunningOwner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newHandoffEngine(t)
		h := e.grant(t)
		time.Sleep(handoffTimeout)
		e.app.self = h.To
		t.Setenv(handoffEnv, h.Token)
		if err := e.app.scan(t.Context()); err == nil || e.scans != 0 {
			t.Fatal("expired candidate scanned")
		}
		t.Setenv(handoffEnv, "")
		e.app.self = "other"
		delete(e.containers, h.From)
		e.app.cfg.once = true
		if err := e.app.scan(t.Context()); err != nil || e.scans != 1 || len(e.containers) != 1 {
			t.Fatalf("single run changed updater or did not recover: %v", err)
		}
		e.app.cfg.once = false
		if err := e.app.scan(t.Context()); err != nil || e.scans != 2 || len(e.containers) != 0 {
			t.Fatalf("persistent recovery: %v", err)
		}
	})
}

func TestRejectUnrelatedCandidate(t *testing.T) {
	e := newHandoffEngine(t)
	h := e.grant(t)
	t.Setenv(handoffEnv, nonce())
	e.app.self = "other"
	if err := e.app.awaitHandoff(t.Context(), os.Getenv(handoffEnv)); err == nil {
		t.Fatal("accepted unrelated candidate")
	}
	if err := e.app.scan(t.Context()); err == nil {
		t.Fatal("unrelated candidate scanned")
	}
	e.app.self = h.To
	t.Setenv(handoffEnv, h.Token)
	delete(e.containers[h.To].Config.Labels, handoffLabel)
	if err := e.app.scan(t.Context()); err == nil || e.scans != 0 || len(e.actions) != 1 {
		t.Fatal("unverified candidate took over")
	}
}

func TestRevokedOwnerRestartsBeforeBusinessScan(t *testing.T) {
	e := newHandoffEngine(t)
	h := e.grant(t)
	if err := e.app.transition(&h, revoked); err != nil {
		t.Fatal(err)
	}
	// Simulate losing the old process immediately after the revocation commit.
	skip, err := e.app.recoverTransfer(t.Context())
	if err != nil || !skip {
		t.Fatalf("restart would immediately self-update again: skip=%t, err=%v", skip, err)
	}
	if skip, err := e.app.recoverTransfer(t.Context()); err != nil || skip {
		t.Fatal("revocation permanently disabled self-update")
	}
}

func TestUnverifiedPreviousOwnerCannotBeRemoved(t *testing.T) {
	e := newHandoffEngine(t)
	h := e.grant(t)
	e.app.self = h.To
	t.Setenv(handoffEnv, h.Token)
	// An operator replaced the old named container. Its ID is different.
	delete(e.containers, h.From)
	replacement := updaterService("third-party")
	replacement.Name = h.Name
	e.containers[replacement.ID] = replacement
	e.fail = "rename"
	if err := e.app.scan(t.Context()); !errors.Is(err, errWaiting) {
		t.Fatalf("expected name conflict, got %v", err)
	}
	if !running(e.containers[replacement.ID]) || e.scans != 0 {
		t.Fatal("touched unrelated container or scanned before cleanup")
	}
	for _, action := range e.actions {
		if strings.Contains(action, replacement.ID) {
			t.Fatal("mutated third-party container")
		}
	}
}
