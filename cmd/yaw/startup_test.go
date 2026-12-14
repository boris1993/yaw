package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
)

func updaterService(id string) container.InspectResponse {
	self := runningService(id, map[string]string{updaterLabel: "true"})
	self.Mounts = []container.MountPoint{{
		Type: mount.TypeVolume, Name: stateVolume, Driver: "local", Destination: stateDir, RW: true,
	}}
	return self
}

func TestUpdaterStartup(t *testing.T) {
	hostname, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		override   string
		setup      func(*container.InspectResponse)
		wantError  string
		persistent bool
	}{
		{name: "single scan with custom hostname", override: "yaw"},
		{name: "persistent starts scanning immediately", persistent: true},
		{name: "Compose project prefixed state volume", setup: func(c *container.InspectResponse) {
			c.Mounts[0].Name = "monitoring_yaw-state"
		}, wantError: "mount the local Docker volume"},
		{name: "read only state volume", setup: func(c *container.InspectResponse) {
			c.Mounts[0].RW = false
		}, wantError: "mount the local Docker volume"},
		{name: "wrong container name", override: "missing", wantError: "identify this updater container"},
		{name: "container is not an updater", setup: func(c *container.InspectResponse) {
			delete(c.Config.Labels, updaterLabel)
		}, wantError: "io.yaw.updater=true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(handoffEnv, "")
			t.Setenv("YAW_CONTAINER", tc.override)
			self := updaterService("yaw")
			if tc.setup != nil {
				tc.setup(&self)
			}
			lookup := hostname
			if tc.override != "" {
				lookup = tc.override
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var scans int
			app, log := apiTestUpdater(t, func(w http.ResponseWriter, req *http.Request) {
				route := req.Method + " " + strings.TrimPrefix(req.URL.Path, "/v1.56")
				switch route {
				case "HEAD /_ping", "GET /_ping":
					w.Header().Set("API-Version", "1.56")
					fmt.Fprint(w, "OK")
				case "GET /containers/" + lookup + "/json":
					if lookup == "missing" {
						http.Error(w, `{"message":"No such container"}`, http.StatusNotFound)
						return
					}
					writeEngineJSON(t, w, self)
				case "GET /containers/json":
					scans++
					writeContainerList(t, w)
					if tc.persistent {
						cancel()
					}
				case "GET /info":
					fmt.Fprint(w, `{}`)
				default:
					t.Errorf("unexpected Docker request: %s", route)
					w.WriteHeader(http.StatusInternalServerError)
				}
			})
			app.self = ""
			app.cfg = settings{once: !tc.persistent, interval: time.Hour}

			err := app.run(ctx)
			switch {
			case tc.wantError != "":
				if err == nil || !strings.Contains(err.Error(), tc.wantError) || scans != 0 {
					t.Fatalf("startup error = %v, scans = %d, want %q and no scans", err, scans, tc.wantError)
				}
			case tc.persistent:
				if err != context.Canceled || scans != 1 || !strings.Contains(log.String(), "scheduled next scan") {
					t.Fatalf("persistent run error = %v, scans = %d, log = %s", err, scans, log)
				}
			default:
				if err != nil || scans != 1 {
					t.Fatalf("one-shot run error = %v, scans = %d", err, scans)
				}
			}
		})
	}
}

func TestCandidateStartupRequiresValidHandoff(t *testing.T) {
	for _, tc := range []struct {
		name      string
		once      bool
		listError bool
		duplicate bool
		badToken  bool
		expired   bool
		want      string
	}{
		{name: "tries to run in single scan mode", once: true, want: "persistent mode"},
		{name: "Docker cannot resolve candidate identity", listError: true, want: "find self-update candidate"},
		{name: "ambiguous candidate identity", duplicate: true, want: "unique self-update candidate"},
		{name: "malformed token", badToken: true, want: "invalid self-update token"},
		{name: "old updater never grants ownership"},
		{name: "failed candidate restarts after grant expired", expired: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token := nonce()
			if tc.badToken {
				token = "invalid"
			}
			t.Setenv(handoffEnv, token)
			self := updaterService("candidate")
			app, _ := apiTestUpdater(t, func(w http.ResponseWriter, req *http.Request) {
				route := req.Method + " " + strings.TrimPrefix(req.URL.Path, "/v1.56")
				switch route {
				case "HEAD /_ping":
					w.Header().Set("API-Version", "1.56")
				case "GET /containers/json":
					if !strings.Contains(req.URL.Query().Get("filters"), handoffLabel+"="+token) {
						t.Error("candidate attempted an unfiltered scan without a handoff")
					}
					if tc.listError {
						http.Error(w, `{"message":"engine unavailable"}`, http.StatusServiceUnavailable)
					} else if tc.duplicate {
						writeContainerList(t, w, self, updaterService("duplicate"))
					} else {
						writeContainerList(t, w, self)
					}
				case "GET /containers/candidate/json":
					writeEngineJSON(t, w, self)
				default:
					t.Errorf("unexpected Docker request: %s", route)
					w.WriteHeader(http.StatusInternalServerError)
				}
			})
			app.cfg.once = tc.once
			if tc.want != "" {
				if err := app.run(t.Context()); err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("candidate startup = %v, want %q", err, tc.want)
				}
				return
			}
			synctest.Test(t, func(t *testing.T) {
				if tc.expired {
					raw, err := json.Marshal(handoff{Token: token, To: self.ID, Until: time.Now().Add(-time.Second)})
					if err != nil {
						t.Fatal(err)
					}
					if err := app.writeState("handoff.json", raw); err != nil {
						t.Fatal(err)
					}
				}
				limit := 450 * time.Millisecond // The caller may cancel before the handoff timeout.
				if tc.expired {
					limit = 3 * handoffTimeout
				}
				ctx, cancel := context.WithTimeout(t.Context(), limit)
				defer cancel()
				err := app.run(ctx)
				if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "wait for update handoff") {
					t.Fatalf("candidate without grant = %v, want handoff wait timeout", err)
				}
				if (ctx.Err() == nil) != tc.expired || app.active(token, self.ID) {
					t.Fatal("candidate used the wrong deadline or became active")
				}
				if _, err := os.Stat(app.statePath("ready-" + token)); err != nil {
					t.Fatalf("candidate did not publish readiness: %v", err)
				}
			})
		})
	}
}

func TestUpdaterStopsWaitingWhenDockerIsUnavailable(t *testing.T) {
	t.Setenv(handoffEnv, "")
	app, _ := apiTestUpdater(t, func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodHead && req.Method != http.MethodGet || !strings.HasSuffix(req.URL.Path, "/_ping") {
			t.Errorf("unexpected request while Docker is unavailable: %s %s", req.Method, req.URL.Path)
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2500*time.Millisecond)
		defer cancel()
		if err := app.run(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("startup wait = %v, want deadline", err)
		}
	})
}

func TestCLIExitCodes(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		host string
		want int
	}{
		{name: "help", args: []string{"--help"}},
		{name: "unsupported flag", args: []string{"--unknown"}, want: 2},
		{name: "zero health timeout", args: []string{"--health-timeout=0s"}, want: 2},
		{name: "invalid Docker endpoint", host: "://", want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previous := os.Args
			t.Cleanup(func() { os.Args = previous })
			os.Args = append([]string{"yaw"}, tc.args...)
			t.Setenv("DOCKER_HOST", tc.host)
			t.Setenv("DOCKER_CERT_PATH", "")
			if got := run(); got != tc.want {
				t.Fatalf("exit code = %d, want %d", got, tc.want)
			}
		})
	}
}
