package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

type registryResolver func(context.Context, name.Tag, ocispec.Platform) (remoteImage, error)

func (r registryResolver) resolve(ctx context.Context, tag name.Tag, platform ocispec.Platform) (remoteImage, error) {
	return r(ctx, tag, platform)
}

func apiTestUpdater(t *testing.T, handler http.HandlerFunc) (*updater, *bytes.Buffer) {
	t.Helper()
	engine, err := client.New(
		client.WithHost("tcp://engine.test:2375"),
		client.WithAPIVersion("1.56"),
		client.WithHTTPClient(&http.Client{Transport: testHTTPTransport{handler}}),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = engine.Close() })

	log := new(bytes.Buffer)
	return &updater{
		engine: engine, log: slog.New(slog.NewJSONHandler(log, nil)),
		state: t.TempDir(), self: "yaw",
	}, log
}

func writeEngineJSON(t *testing.T, w http.ResponseWriter, body any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(body); err != nil {
		t.Errorf("write Docker fixture: %v", err)
	}
}

func writeContainerList(t *testing.T, w http.ResponseWriter, services ...container.InspectResponse) {
	t.Helper()
	rows := make([]container.Summary, 0, len(services))
	for _, service := range services {
		rows = append(rows, container.Summary{ID: service.ID})
	}
	writeEngineJSON(t, w, rows)
}

func runningService(id string, labels map[string]string) container.InspectResponse {
	return container.InspectResponse{
		ID: id, Name: "/" + id, Image: "sha256:running",
		Config: &container.Config{Image: "registry.test/" + id + ":stable", Labels: labels},
		State:  &container.State{Running: true}, HostConfig: &container.HostConfig{},
		NetworkSettings: &container.NetworkSettings{},
	}
}

func TestScanOnlyQueriesRegistryForSelectedContainers(t *testing.T) {
	t.Setenv(handoffEnv, "")
	for _, mode := range []struct {
		name      string
		labelOnly bool
		want      []string
	}{
		{name: "default", want: []string{"web", "worker"}},
		{name: "opt in", labelOnly: true, want: []string{"worker"}},
	} {
		t.Run(mode.name, func(t *testing.T) {
			services := []container.InspectResponse{
				runningService("web", nil),
				runningService("worker", map[string]string{enableLabel: "true"}),
				runningService("database", map[string]string{enableLabel: "false"}),
				runningService("paused", map[string]string{enableLabel: "true"}),
				runningService("pinned", map[string]string{enableLabel: "true"}),
				runningService("yaw", map[string]string{updaterLabel: "true", enableLabel: "true"}),
			}
			services[3].State.Paused = true
			services[4].Config.Image += "@sha256:" + strings.Repeat("a", 64)

			app, _ := apiTestUpdater(t, func(w http.ResponseWriter, req *http.Request) {
				path := strings.TrimPrefix(req.URL.Path, "/v1.56")
				switch {
				case req.Method == http.MethodGet && path == "/containers/json":
					writeContainerList(t, w, services...)
				case req.Method == http.MethodGet && path == "/images/sha256:running/json":
					fmt.Fprint(w, `{"Os":"linux","Architecture":"amd64"}`)
				default:
					for _, service := range services {
						if req.Method == http.MethodGet && path == "/containers/"+service.ID+"/json" {
							writeEngineJSON(t, w, service)
							return
						}
					}
					t.Errorf("unexpected Docker request: %s %s", req.Method, path)
					http.Error(w, "unexpected action", http.StatusInternalServerError)
				}
			})
			app.cfg = settings{once: true, labelOnly: mode.labelOnly}
			var checked []string
			app.registry = registryResolver(func(_ context.Context, tag name.Tag, _ ocispec.Platform) (remoteImage, error) {
				checked = append(checked, tag.RepositoryStr())
				return remoteImage{config: "sha256:running"}, nil
			})

			if err := app.scan(context.Background()); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(checked, mode.want) {
				t.Fatalf("checked %v, want %v", checked, mode.want)
			}
		})
	}
}

func TestScanContinuesAfterPullFailureWithoutChangingMonitorOnlyContainer(t *testing.T) {
	t.Setenv(handoffEnv, "")
	web := runningService("web", nil)
	worker := runningService("worker", map[string]string{monitorLabel: "true"})
	newDigest := "sha256:" + strings.Repeat("a", 64)
	var checked []string
	var pulls int

	var log *bytes.Buffer
	app, log := apiTestUpdater(t, func(w http.ResponseWriter, req *http.Request) {
		route := req.Method + " " + strings.TrimPrefix(req.URL.Path, "/v1.56")
		switch route {
		case "GET /containers/json":
			writeContainerList(t, w, web, worker)
		case "GET /containers/web/json":
			writeEngineJSON(t, w, web)
		case "GET /containers/worker/json":
			writeEngineJSON(t, w, worker)
		case "GET /images/sha256:running/json":
			fmt.Fprint(w, `{"Os":"linux","Architecture":"amd64"}`)
		case "POST /images/create":
			pulls++
			if !strings.Contains(log.String(), `"msg":"starting update"`) {
				t.Error("update start was not logged before requesting the image pull")
			}
			if q := req.URL.Query(); q.Get("fromImage") != "registry.test/web" || q.Get("tag") != newDigest {
				t.Errorf("unexpected pull target: %v", q)
			}
			fmt.Fprintln(w, `{"errorDetail":{"message":"registry unavailable"},"error":"registry unavailable"}`)
		default:
			t.Errorf("unexpected Docker request: %s", route)
			http.Error(w, "unexpected action", http.StatusInternalServerError)
		}
	})
	app.registry = registryResolver(func(_ context.Context, tag name.Tag, _ ocispec.Platform) (remoteImage, error) {
		checked = append(checked, tag.RepositoryStr())
		return remoteImage{pinned: tag.Context().Digest(newDigest).Name(), manifest: newDigest, config: "sha256:updated"}, nil
	})

	err := app.scan(context.Background())
	if err == nil || pulls != 1 || !slices.Equal(checked, []string{"web", "worker"}) {
		t.Fatalf("scan result: %v, pulls: %d, checked: %v", err, pulls, checked)
	}
	if output := log.String(); !strings.Contains(output, "registry unavailable") ||
		!strings.Contains(output, `"monitor_only":true`) || !strings.Contains(output, `"result":"update available"`) {
		t.Fatalf("missing pull failure or monitor-only result: %s", output)
	}
}

func TestScanDoesNotOverlapAnotherInstance(t *testing.T) {
	t.Setenv(handoffEnv, "")
	var scans, discoveries int
	app, _ := apiTestUpdater(t, func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/info") {
			discoveries++
			fmt.Fprint(w, `{}`)
			return
		}
		if req.Method != http.MethodGet || !strings.HasSuffix(req.URL.Path, "/containers/json") {
			t.Errorf("unexpected Docker request: %s %s", req.Method, req.URL.Path)
			http.Error(w, "unexpected action", http.StatusInternalServerError)
			return
		}
		scans++
		fmt.Fprint(w, `[]`)
	})

	other := &updater{state: app.state}
	lock, err := other.lockState()
	if err != nil {
		t.Fatal(err)
	}
	err = app.scan(context.Background())
	unlockState(lock)
	if !errors.Is(err, errBusy) || scans != 0 || discoveries != 0 {
		t.Fatalf("overlapping scan result: %v, Docker scans: %d, discoveries: %d", err, scans, discoveries)
	}

	if err := app.scan(context.Background()); err != nil || scans != 1 {
		t.Fatalf("scan after releasing the lock: %v, Docker scans: %d", err, scans)
	}
}

func TestScanContinuesWhenSelfUpdateCannotStart(t *testing.T) {
	checkFailedCandidate(t, false)
}

func TestScanContinuesAfterCandidateReadinessTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		checkFailedCandidate(t, true)
		if elapsed := time.Since(start); elapsed != handoffTimeout {
			t.Fatalf("readiness wait = %v, want %v", elapsed, handoffTimeout)
		}
	})
}

func checkFailedCandidate(t *testing.T, stall bool) {
	t.Helper()
	t.Setenv(handoffEnv, "")
	self := runningService("yaw", map[string]string{updaterLabel: "true"})
	business := runningService("web", nil)
	newDigest := "sha256:" + strings.Repeat("a", 64)
	var checked []string
	var startedCandidate, restartDisabled, stopped bool

	app, log := apiTestUpdater(t, func(w http.ResponseWriter, req *http.Request) {
		route := req.Method + " " + strings.TrimPrefix(req.URL.Path, "/v1.56")
		switch route {
		case "GET /containers/json":
			writeContainerList(t, w, business, self)
		case "GET /containers/yaw/json":
			writeEngineJSON(t, w, self)
		case "GET /containers/web/json":
			writeEngineJSON(t, w, business)
		case "GET /images/sha256:running/json":
			fmt.Fprint(w, `{"Os":"linux","Architecture":"amd64"}`)
		case "POST /images/create":
			fmt.Fprintln(w, `{"status":"Downloaded image"}`)
		case "POST /images/registry.test/yaw@" + newDigest + "/tag":
			w.WriteHeader(http.StatusCreated)
		case "POST /containers/create":
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"Id":"candidate"}`)
		case "GET /containers/candidate/json":
			fmt.Fprintf(w, `{"Id":"candidate","Image":"sha256:updated","Config":{},"State":{"Running":%t}}`, startedCandidate)
		case "POST /containers/candidate/start":
			startedCandidate = true
			if stall {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			http.Error(w, `{"message":"exec format error"}`, http.StatusInternalServerError)
		case "POST /containers/candidate/update":
			var change struct{ RestartPolicy container.RestartPolicy }
			if err := json.NewDecoder(req.Body).Decode(&change); err != nil {
				t.Fatal(err)
			}
			restartDisabled = change.RestartPolicy.Name == "no"
			fmt.Fprint(w, `{"Warnings":[]}`)
		case "POST /containers/candidate/stop":
			stopped = restartDisabled
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected Docker request: %s", route)
			http.Error(w, "unexpected action", http.StatusInternalServerError)
		}
	})
	app.registry = registryResolver(func(_ context.Context, tag name.Tag, _ ocispec.Platform) (remoteImage, error) {
		repo := tag.RepositoryStr()
		checked = append(checked, repo)
		if repo == "yaw" {
			return remoteImage{pinned: tag.Context().Digest(newDigest).Name(), manifest: newDigest, config: "sha256:updated"}, nil
		}
		return remoteImage{config: "sha256:running"}, nil
	})

	err := app.scan(context.Background())
	if err == nil || !startedCandidate || !slices.Equal(checked, []string{"yaw", "web"}) {
		t.Fatalf("scan result: %v, started candidate: %v, checked: %v", err, startedCandidate, checked)
	}
	if grant, err := app.readGrant(); err != nil || grant.To != "" || !stopped {
		t.Fatalf("candidate cleanup failed: stopped=%t, granted=%t, err=%v", stopped, grant.To != "", err)
	}
	reason := "exec format error"
	if stall {
		reason = "context deadline exceeded"
	}
	if output := log.String(); !strings.Contains(output, reason) ||
		!strings.Contains(output, `"container_id":"web"`) || !strings.Contains(output, `"result":"current"`) {
		t.Fatalf("missing candidate failure or business scan result: %s", output)
	}
}

func TestReplaceLeavesAnUnhealthyContainerForInspection(t *testing.T) {
	old := runningService("web", nil)
	started := false
	removedOld := false
	app, _ := apiTestUpdater(t, func(w http.ResponseWriter, req *http.Request) {
		route := req.Method + " " + strings.TrimPrefix(req.URL.Path, "/v1.56")
		switch route {
		case "POST /containers/create":
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"Id":"replacement"}`)
		case "GET /containers/replacement/json":
			if started {
				fmt.Fprint(w, `{"Image":"sha256:updated","State":{"Running":true,"Health":{"Status":"unhealthy"}},"Config":{"Healthcheck":{"Test":["CMD","healthcheck"]}}}`)
			} else {
				fmt.Fprint(w, `{"Image":"sha256:updated","Config":{"Healthcheck":{"Test":["CMD","healthcheck"]}}}`)
			}
		case "GET /containers/web/json":
			writeEngineJSON(t, w, old)
		case "POST /containers/web/stop", "POST /containers/replacement/rename":
			w.WriteHeader(http.StatusNoContent)
		case "DELETE /containers/web":
			removedOld = true
			if req.URL.Query().Get("v") == "1" {
				t.Error("remove requested deleting application volumes")
			}
			w.WriteHeader(http.StatusNoContent)
		case "POST /containers/replacement/start":
			started = true
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected Docker request, including rollback or cleanup: %s", route)
			http.Error(w, "unexpected action", http.StatusInternalServerError)
		}
	})
	opts := client.ContainerCreateOptions{Config: old.Config}
	target := targetImage{remoteImage: remoteImage{config: "sha256:updated"}}
	app.cfg.healthTimeout = time.Second

	err := app.replace(context.Background(), old, opts, target)
	if err == nil || !strings.Contains(err.Error(), "unhealthy") || !started || !removedOld {
		t.Fatalf("expected the unhealthy replacement to be reported and kept, got %v", err)
	}
}

func TestScanContinuesAfterHealthQueryTimesOut(t *testing.T) {
	t.Setenv(handoffEnv, "")
	for _, tc := range []struct {
		name        string
		blockedAt   int
		healthLimit time.Duration
	}{
		{name: "first query", blockedAt: 1, healthLimit: 100 * time.Millisecond},
		{name: "later query", blockedAt: 2, healthLimit: 900 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			web := runningService("web", nil)
			worker := runningService("worker", nil)
			digest := "sha256:" + strings.Repeat("a", 64)
			started := false
			queries := 0
			var queryErr error
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()

			app, log := apiTestUpdater(t, func(w http.ResponseWriter, req *http.Request) {
				route := req.Method + " " + strings.TrimPrefix(req.URL.Path, "/v1.56")
				switch route {
				case "GET /containers/json":
					writeContainerList(t, w, web, worker)
				case "GET /containers/web/json":
					writeEngineJSON(t, w, web)
				case "GET /containers/worker/json":
					writeEngineJSON(t, w, worker)
				case "GET /images/sha256:running/json":
					fmt.Fprint(w, `{"Os":"linux","Architecture":"amd64"}`)
				case "POST /images/create":
					fmt.Fprintln(w, `{"status":"Downloaded image"}`)
				case "POST /images/registry.test/web@" + digest + "/tag":
					w.WriteHeader(http.StatusCreated)
				case "POST /containers/create":
					w.WriteHeader(http.StatusCreated)
					fmt.Fprint(w, `{"Id":"replacement"}`)
				case "GET /containers/replacement/json":
					if !started {
						fmt.Fprint(w, `{"Image":"sha256:updated","Config":{"Healthcheck":{"Test":["CMD","healthcheck"]}}}`)
						return
					}
					queries++
					if queries == tc.blockedAt {
						select {
						case <-req.Context().Done():
							queryErr = req.Context().Err()
						case <-ctx.Done():
							t.Error("health request outlived its deadline")
						}
						// A response arriving after the deadline cannot validate the container.
						fmt.Fprint(w, `{"State":{"Running":true,"Health":{"Status":"healthy"}}}`)
						return
					}
					fmt.Fprint(w, `{"State":{"Running":true,"Health":{"Status":"starting"}}}`)
				case "POST /containers/web/stop", "DELETE /containers/web", "POST /containers/replacement/rename":
					w.WriteHeader(http.StatusNoContent)
				case "POST /containers/replacement/start":
					started = true
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected Docker request, including rollback or cleanup: %s", route)
					http.Error(w, "unexpected action", http.StatusInternalServerError)
				}
			})
			app.cfg.healthTimeout = tc.healthLimit
			app.cfg.observation = 25 * time.Millisecond
			var checked []string
			app.registry = registryResolver(func(_ context.Context, tag name.Tag, _ ocispec.Platform) (remoteImage, error) {
				repo := tag.RepositoryStr()
				checked = append(checked, repo)
				if repo == "web" {
					return remoteImage{pinned: tag.Context().Digest(digest).Name(), config: "sha256:updated"}, nil
				}
				return remoteImage{config: "sha256:running"}, nil
			})

			if err := app.scan(ctx); err == nil || ctx.Err() != nil {
				t.Fatalf("expected a container failure within the scan, got %v (scan context: %v)", err, ctx.Err())
			}
			if !errors.Is(queryErr, context.DeadlineExceeded) || queries != tc.blockedAt {
				t.Fatalf("health queries: %d, blocked request result: %v", queries, queryErr)
			}
			if !slices.Equal(checked, []string{"web", "worker"}) || !strings.Contains(log.String(), "health check timed out") {
				t.Fatalf("scan did not report the timeout or continue to the next container: %v\n%s", checked, log.String())
			}
		})
	}
}

func TestValidateReplacement(t *testing.T) {
	t.Run("waits for a healthy replacement", func(t *testing.T) {
		queries := 0
		app, _ := apiTestUpdater(t, func(w http.ResponseWriter, _ *http.Request) {
			queries++
			status := container.Starting
			if queries > 1 {
				status = container.Healthy
			}
			writeEngineJSON(t, w, container.InspectResponse{State: &container.State{
				Running: true, Health: &container.Health{Status: status},
			}})
		})
		app.cfg.healthTimeout = 2 * time.Second
		if err := app.validate(t.Context(), stagedContainer{id: "replacement", hasHealthcheck: true}); err != nil || queries != 2 {
			t.Fatalf("validation result: %v, queries: %d", err, queries)
		}
	})

	t.Run("observes a replacement without a health check", func(t *testing.T) {
		queries := 0
		app, _ := apiTestUpdater(t, func(w http.ResponseWriter, _ *http.Request) {
			queries++
			fmt.Fprint(w, `{"State":{"Running":true}}`)
		})
		app.cfg.observation = 100 * time.Millisecond
		started := time.Now()
		if err := app.validate(t.Context(), stagedContainer{id: "replacement"}); err != nil || queries < 2 || time.Since(started) < app.cfg.observation {
			t.Fatalf("observation result: %v, queries: %d, elapsed: %s", err, queries, time.Since(started))
		}
	})

	t.Run("observation fails when a query expires", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		app, _ := apiTestUpdater(t, func(w http.ResponseWriter, req *http.Request) {
			<-req.Context().Done()
			fmt.Fprint(w, `{"State":{"Running":true}}`)
		})
		app.cfg.observation = 50 * time.Millisecond
		err := app.validate(ctx, stagedContainer{id: "replacement"})
		if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			t.Fatalf("observation result: %v, parent context: %v", err, ctx.Err())
		}
	})

	t.Run("missing state fails validation", func(t *testing.T) {
		app, _ := apiTestUpdater(t, func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, `{}`)
		})
		app.cfg.observation = time.Second
		if err := app.validate(t.Context(), stagedContainer{id: "replacement"}); err == nil {
			t.Fatal("missing state was accepted")
		}
	})

	t.Run("parent cancellation interrupts the query", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		app, _ := apiTestUpdater(t, func(w http.ResponseWriter, _ *http.Request) {
			cancel()
			fmt.Fprint(w, `{"State":{"Running":true,"Health":{"Status":"healthy"}}}`)
		})
		app.cfg.healthTimeout = time.Second
		if err := app.validate(ctx, stagedContainer{id: "replacement", hasHealthcheck: true}); !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want parent cancellation", err)
		}
	})
}

func TestHandoffReservesTheNextScanForTheNewInstance(t *testing.T) {
	t.Setenv(handoffEnv, "")
	var retired bool
	var scans int
	app, _ := apiTestUpdater(t, func(w http.ResponseWriter, req *http.Request) {
		route := req.Method + " " + strings.TrimPrefix(req.URL.Path, "/v1.56")
		switch route {
		case "DELETE /containers/previous-yaw":
			retired = true
			w.WriteHeader(http.StatusNoContent)
		case "GET /info":
			fmt.Fprint(w, `{}`)
		case "GET /containers/json":
			scans++
			fmt.Fprint(w, `[]`)
		default:
			t.Errorf("unexpected Docker request: %s", route)
			http.Error(w, "unexpected action", http.StatusInternalServerError)
		}
	})
	grant := handoff{Token: nonce(), From: "previous-yaw", To: "new-yaw", Until: time.Now().Add(time.Minute)}
	raw, err := json.Marshal(grant)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.writeState("handoff.json", raw); err != nil {
		t.Fatal(err)
	}

	app.self = "run-once"
	if err := app.scan(context.Background()); !errors.Is(err, errBusy) || scans != 0 || retired {
		t.Fatalf("one-shot scan during handoff: %v, scans=%d, retired=%v", err, scans, retired)
	}

	app.self = grant.To
	t.Setenv(handoffEnv, grant.Token)
	if err := app.scan(context.Background()); err != nil || scans != 1 || !retired || !app.active(grant.Token, grant.To) {
		t.Fatalf("new instance could not take over: %v, scans=%d, retired=%v", err, scans, retired)
	}
}

func TestScanContinuesWhenContainerInventoryChanges(t *testing.T) {
	t.Setenv(handoffEnv, "")
	removed := runningService("removed", nil)
	inaccessible := runningService("inaccessible", nil)
	worker := runningService("worker", nil)
	var checks int
	var log *bytes.Buffer
	app, log := apiTestUpdater(t, func(w http.ResponseWriter, req *http.Request) {
		switch route := req.Method + " " + strings.TrimPrefix(req.URL.Path, "/v1.56"); route {
		case "GET /containers/json":
			if !strings.Contains(log.String(), `"msg":"scan started"`) {
				t.Error("scan start was not logged before requesting the container list")
			}
			writeContainerList(t, w, removed, inaccessible, worker)
		case "GET /containers/removed/json":
			http.Error(w, `{"message":"No such container"}`, http.StatusNotFound)
		case "GET /containers/inaccessible/json":
			http.Error(w, `{"message":"inspect unavailable"}`, http.StatusInternalServerError)
		case "GET /containers/worker/json":
			writeEngineJSON(t, w, worker)
		case "GET /images/sha256:running/json":
			fmt.Fprint(w, `{"Os":"linux","Architecture":"amd64"}`)
		default:
			t.Errorf("unexpected Docker request: %s", route)
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	app.registry = registryResolver(func(_ context.Context, tag name.Tag, _ ocispec.Platform) (remoteImage, error) {
		checks++
		if tag.RepositoryStr() != worker.ID {
			t.Errorf("checked %s, want %s", tag.RepositoryStr(), worker.ID)
		}
		return remoteImage{config: worker.Image}, nil
	})
	err := app.scan(t.Context())
	if err == nil || err.Error() != "1 container operations failed" || checks != 1 {
		t.Fatalf("scan = %v, registry checks = %d, want one failure and one check", err, checks)
	}
	if output := log.String(); !strings.Contains(output, "inspect unavailable") || strings.Contains(output, "No such container") {
		t.Fatalf("unexpected inspection logs: %s", output)
	}
}

func TestProcessChecksImageBeforeMutatingDocker(t *testing.T) {
	for _, tc := range []struct {
		name      string
		setup     func(*container.InspectResponse)
		inspect   string
		resolve   string
		want      string
		wantStage string
	}{
		{name: "invalid image reference", setup: func(c *container.InspectResponse) { c.Config.Image = "web:bad tag" }, want: "image reference"},
		{name: "config unavailable", setup: func(c *container.InspectResponse) { c.Config = nil }, want: "configuration missing"},
		{name: "local image removed", inspect: "gone", want: "inspect running image"},
		{name: "image platform unknown", inspect: "unknown", want: "unknown platform"},
		{name: "registry check denied", resolve: "denied", want: "registry check"},
		{name: "matching platform manifest despite changed config", setup: func(c *container.InspectResponse) {
			c.ImageManifestDescriptor = &ocispec.Descriptor{Digest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				Platform: &ocispec.Platform{OS: "linux", Architecture: "arm64"}}
		}, wantStage: "current"},
		{name: "unsafe to replace auto removal container", setup: func(c *container.InspectResponse) {
			c.HostConfig.AutoRemove = true
		}, wantStage: "container skipped"},
		{name: "Docker denies pull request", want: "pull", wantStage: "pull"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := runningService("web", nil)
			if tc.setup != nil {
				tc.setup(&service)
			}
			var pulls, checks int
			app, log := apiTestUpdater(t, func(w http.ResponseWriter, req *http.Request) {
				switch route := req.Method + " " + strings.TrimPrefix(req.URL.Path, "/v1.56"); route {
				case "GET /images/sha256:running/json":
					switch tc.inspect {
					case "gone":
						http.Error(w, `{"message":"image removed"}`, http.StatusNotFound)
					case "unknown":
						fmt.Fprint(w, `{}`)
					default:
						fmt.Fprint(w, `{"Os":"linux","Architecture":"amd64"}`)
					}
				case "POST /images/create":
					pulls++
					http.Error(w, `{"message":"pull denied"}`, http.StatusForbidden)
				default:
					t.Errorf("unexpected Docker request: %s", route)
					w.WriteHeader(http.StatusInternalServerError)
				}
			})
			app.registry = registryResolver(func(_ context.Context, tag name.Tag, platform ocispec.Platform) (remoteImage, error) {
				checks++
				if tc.resolve == "denied" {
					return remoteImage{}, errors.New("access denied")
				}
				if descriptor := service.ImageManifestDescriptor; descriptor != nil && platform.Architecture != descriptor.Platform.Architecture {
					t.Errorf("resolved platform %s, want %s", platform.Architecture, descriptor.Platform.Architecture)
				}
				manifest := "sha256:" + strings.Repeat("a", 64)
				return remoteImage{pinned: tag.Context().Digest(manifest).Name(), manifest: manifest, config: "sha256:updated"}, nil
			})
			err := app.process(t.Context(), app.registry, service, nil)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("process = %v, want error containing %q", err, tc.want)
			}
			wantPulls := 0
			if tc.wantStage == "pull" {
				wantPulls = 1
			} else if !strings.Contains(log.String(), tc.wantStage) {
				t.Fatalf("missing check result %q in %s", tc.wantStage, log)
			}
			if pulls != wantPulls {
				t.Fatalf("pulls = %d, want %d", pulls, wantPulls)
			}
			wantChecks := 0
			if tc.resolve != "" || tc.wantStage != "" {
				wantChecks = 1
			}
			if checks != wantChecks {
				t.Fatalf("registry checks = %d, want %d", checks, wantChecks)
			}
		})
	}
}
