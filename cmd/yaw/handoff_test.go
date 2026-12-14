package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
)

func TestSelfUpdateTransfersScanOwnership(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail string
	}{
		{name: "candidate accepts handoff"},
		{name: "candidate exits before readiness", fail: "readiness"},
		{name: "candidate name cannot be reserved", fail: "rename"},
		{name: "old restart policy cannot be disabled", fail: "policy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(handoffEnv, "")
			old := updaterService("yaw")
			old.HostConfig.RestartPolicy.Name = "unless-stopped"
			candidate := updaterService("candidate")
			candidate.Image = "sha256:updated"
			candidate.State = &container.State{Status: "created"}
			target := targetImage{remoteImage: remoteImage{config: candidate.Image}}
			var token string
			var app *updater
			var actions []string
			app, _ = apiTestUpdater(t, func(w http.ResponseWriter, req *http.Request) {
				route := req.Method + " " + strings.TrimPrefix(req.URL.Path, "/v1.56")
				switch route {
				case "POST /containers/create":
					var config container.Config
					if err := json.NewDecoder(req.Body).Decode(&config); err != nil {
						t.Fatal(err)
					}
					token = config.Labels[handoffLabel]
					if token == "" || !slices.Contains(config.Env, handoffEnv+"="+token) {
						t.Fatalf("candidate created without matching handoff label and environment")
					}
					w.WriteHeader(http.StatusCreated)
					fmt.Fprint(w, `{"Id":"candidate"}`)
				case "GET /containers/candidate/json":
					writeEngineJSON(t, w, candidate)
				case "POST /containers/candidate/start":
					actions = append(actions, "start candidate")
					if tc.fail == "readiness" {
						candidate.State = &container.State{Status: "exited", ExitCode: 1}
					} else {
						candidate.State = &container.State{Status: "running", Running: true}
						// Model the candidate's readiness signal on the shared volume.
						if err := app.writeState("ready-"+token, []byte(candidate.ID)); err != nil {
							t.Fatal(err)
						}
					}
					w.WriteHeader(http.StatusNoContent)
				case "GET /containers/yaw/json":
					writeEngineJSON(t, w, old)
				case "POST /containers/yaw/rename", "POST /containers/candidate/rename":
					name := req.URL.Query().Get("name")
					id := strings.Split(req.URL.Path, "/")[3]
					actions = append(actions, "rename "+id+" "+name)
					if tc.fail == "rename" && id == candidate.ID && name == "yaw" {
						http.Error(w, `{"message":"name already in use"}`, http.StatusConflict)
						return
					}
					w.WriteHeader(http.StatusNoContent)
				case "POST /containers/yaw/update", "POST /containers/candidate/update":
					var config struct{ RestartPolicy container.RestartPolicy }
					if err := json.NewDecoder(req.Body).Decode(&config); err != nil {
						t.Fatal(err)
					}
					id := strings.Split(req.URL.Path, "/")[3]
					actions = append(actions, "policy "+id+" "+string(config.RestartPolicy.Name))
					if tc.fail == "policy" && id == old.ID {
						http.Error(w, `{"message":"cannot change restart policy"}`, http.StatusInternalServerError)
						return
					}
					fmt.Fprint(w, `{"Warnings":[]}`)
				case "POST /containers/candidate/stop":
					actions = append(actions, "stop candidate")
					w.WriteHeader(http.StatusNoContent)
				case "DELETE /containers/yaw":
					actions = append(actions, "retire old updater")
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected Docker request: %s", route)
					w.WriteHeader(http.StatusInternalServerError)
				}
			})
			opts, err := prepare(old, image.InspectResponse{}, nil, target)
			if err != nil {
				t.Fatal(err)
			}
			err = app.selfUpdate(t.Context(), old, opts, target)
			want := []string{"start candidate"}
			if tc.fail != "readiness" {
				want = append(want, "rename yaw yaw-retired-"+token, "rename candidate yaw")
			}
			if tc.fail == "" || tc.fail == "policy" {
				want = append(want, "policy candidate unless-stopped", "policy yaw no")
			}
			if tc.fail == "" {
				if !errors.Is(err, errHandedOff) {
					t.Fatalf("self-update = %v, want successful handoff", err)
				}
				t.Setenv(handoffEnv, token)
				app.self = candidate.ID
				if err := app.awaitHandoff(t.Context(), token); err != nil {
					t.Fatal(err)
				}
				if err := app.claimHandoff(t.Context()); err != nil {
					t.Fatal(err)
				}
				if !app.active(token, candidate.ID) {
					t.Fatal("candidate did not become active")
				}
				want = append(want, "retire old updater")
			} else {
				if err == nil || errors.Is(err, errHandedOff) {
					t.Fatalf("self-update = %v, want failure", err)
				}
				grant, err := app.readGrant()
				if err != nil || grant.To != "" {
					t.Fatalf("failed candidate received a grant: %+v, %v", grant, err)
				}
				want = append(want, "policy candidate no", "stop candidate")
				if tc.fail == "policy" {
					want = append(want, "rename candidate yaw-stage-"+token)
				}
				if tc.fail != "readiness" {
					want = append(want, "rename yaw yaw")
				}
			}
			if !slices.Equal(actions, want) {
				t.Fatalf("Docker actions = %q, want %q", actions, want)
			}
		})
	}
}

func TestExpiredHandoffDoesNotBlockAnotherUpdater(t *testing.T) {
	t.Setenv(handoffEnv, "")
	token := nonce()
	app, _ := apiTestUpdater(t, func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/info") {
			fmt.Fprint(w, `{}`)
			return
		}
		if req.Method != http.MethodGet || !strings.HasSuffix(req.URL.Path, "/containers/json") {
			t.Errorf("unexpected Docker request: %s %s", req.Method, req.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		writeContainerList(t, w)
	})
	synctest.Test(t, func(t *testing.T) {
		raw, err := json.Marshal(handoff{Token: token, From: "previous-yaw", To: "candidate", Until: time.Now().Add(handoffTimeout)})
		if err != nil {
			t.Fatal(err)
		}
		if err := app.writeState("handoff.json", raw); err != nil {
			t.Fatal(err)
		}
		// The candidate exited after the grant was written but before claiming it.
		if err := app.scan(t.Context()); !errors.Is(err, errBusy) {
			t.Fatalf("unclaimed handoff must remain reserved: %v", err)
		}
		time.Sleep(handoffTimeout + time.Nanosecond)
		if err := app.scan(t.Context()); err != nil {
			t.Fatalf("expired handoff blocked scanning: %v", err)
		}
		t.Setenv(handoffEnv, token)
		app.self = "candidate"
		if err := app.scan(t.Context()); err == nil || !strings.Contains(err.Error(), "did not receive an active handoff") {
			t.Fatalf("expired candidate was allowed to scan: %v", err)
		}
		if app.active(token, app.self) {
			t.Fatal("expired candidate became active")
		}
	})
}
