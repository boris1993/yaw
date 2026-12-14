package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/moby/moby/api/types/container"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

const mirrorTestImage = "library/yaw-mirror-fixture:stable"

func mirrorImage(t *testing.T, arch, revision string) v1.Image {
	t.Helper()
	cfg, err := empty.Image.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	cfg = cfg.DeepCopy()
	cfg.OS, cfg.Architecture = "linux", arch
	cfg.Config.Labels = map[string]string{"revision": revision}
	image, err := mutate.ConfigFile(empty.Image, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return image
}

func mirrorFixture(t *testing.T, image v1.Image, others ...v1.Image) http.Handler {
	t.Helper()
	store := registry.New(registry.Logger(log.New(io.Discard, "", 0)))
	ref, err := name.NewTag("fixture.test/" + mirrorTestImage)
	if err != nil {
		t.Fatal(err)
	}
	options := []remote.Option{remote.WithTransport(testHTTPTransport{store})}
	if len(others) == 0 {
		if err := remote.Write(ref, image, options...); err != nil {
			t.Fatal(err)
		}
		return store
	}
	var index v1.ImageIndex = empty.Index
	for _, item := range append([]v1.Image{image}, others...) {
		config, err := item.ConfigFile()
		if err != nil {
			t.Fatal(err)
		}
		index = mutate.AppendManifests(index, mutate.IndexAddendum{Add: item, Descriptor: v1.Descriptor{Platform: config.Platform()}})
	}
	if err := remote.WriteIndex(ref, index, options...); err != nil {
		t.Fatal(err)
	}
	return store
}

func TestRegistryMirrorOrderAndFallback(t *testing.T) {
	wanted := mirrorImage(t, "arm64", "current")
	wantDigest, err := wanted.Digest()
	if err != nil {
		t.Fatal(err)
	}
	good := mirrorFixture(t, wanted, mirrorImage(t, "amd64", "other"))
	wrong := mirrorFixture(t, mirrorImage(t, "amd64", "wrong"))
	first, second, hub := "first.test", "second.test", "index.docker.io"
	for _, tc := range []struct {
		name, image string
		mode        string
		wantHosts   []string
		wantErr     string
	}{
		{name: "first hit", image: mirrorTestImage, mode: "hit", wantHosts: []string{first}},
		{name: "first platform mismatch", image: "docker.io/" + mirrorTestImage, mode: "platform", wantHosts: []string{first, second}},
		{name: "first timeout", image: "index.docker.io/" + mirrorTestImage, mode: "timeout", wantHosts: []string{first, second}},
		{name: "fall back to Hub", image: mirrorTestImage, mode: "upstream", wantHosts: []string{first, second, hub}},
		{name: "all failed", image: mirrorTestImage, mode: "fail", wantHosts: []string{first, second, hub}, wantErr: "Docker Hub: HTTP 404"},
		{name: "cancel", image: mirrorTestImage, mode: "cancel", wantHosts: []string{first}, wantErr: "context canceled"},
		{name: "cancel during fallback", image: mirrorTestImage, mode: "cancel upstream", wantHosts: []string{first, second, hub}, wantErr: "context canceled"},
		{name: "other registry", image: "ghcr.io/" + mirrorTestImage, wantHosts: []string{"ghcr.io"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				var hosts []string
				resolver := anonymousRegistry{
					mirrors: registryMirrors([]string{"https://" + first, "https://" + second}, slog.Default()),
					transport: testHTTPTransport{http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
						host := req.URL.Host
						if host == "registry-1.docker.io" {
							host = hub
						}
						if req.URL.Path == "/v2/" {
							hosts = append(hosts, host)
						}
						switch {
						case host == first && tc.mode == "timeout":
							<-req.Context().Done()
							w.WriteHeader(http.StatusNotFound)
						case host == first && tc.mode == "cancel", host == hub && tc.mode == "cancel upstream":
							cancel()
							w.WriteHeader(http.StatusNotFound)
						case host == first && tc.mode == "platform":
							wrong.ServeHTTP(w, req)
						case tc.mode == "fail", tc.mode == "upstream" && host != hub, tc.mode == "cancel upstream":
							w.WriteHeader(http.StatusNotFound)
						default:
							good.ServeHTTP(w, req)
						}
					})},
				}
				tag, err := imageTag(tc.image)
				if err != nil {
					t.Fatal(err)
				}
				got, err := resolver.resolve(ctx, tag, ocispec.Platform{OS: "linux", Architecture: "arm64"})
				if !slices.Equal(hosts, tc.wantHosts) {
					t.Fatalf("hosts = %v, want %v", hosts, tc.wantHosts)
				}
				if tc.wantErr != "" {
					if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
						t.Fatalf("resolve error = %v, want %q", err, tc.wantErr)
					}
					if tc.wantErr == "context canceled" && !errors.Is(err, context.Canceled) {
						t.Fatalf("resolve error lost cancellation: %v", err)
					}
					return
				}
				wantPinned := tag.Context().Digest(wantDigest.String()).Name()
				if err != nil || got.manifest != wantDigest.String() || got.pinned != wantPinned {
					t.Fatalf("resolve = %+v, %v, want pinned %s", got, err, wantPinned)
				}
			})
		})
	}
}

func TestRegistryMirrorProtocolPrefixAndRedirects(t *testing.T) {
	image := mirrorImage(t, "arm64", "current")
	config, err := image.ConfigName()
	if err != nil {
		t.Fatal(err)
	}
	store := mirrorFixture(t, image)
	for _, scheme := range []string{"http", "https"} {
		t.Run(scheme, func(t *testing.T) {
			const host = "mirror.local:5443"
			resolver := anonymousRegistry{
				mirrors: registryMirrors([]string{scheme + "://" + host + "/cache/"}, slog.Default()),
				transport: testHTTPTransport{http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					if req.URL.Host == host && strings.HasPrefix(req.URL.Path, "/cache/") && req.URL.Scheme != scheme {
						t.Errorf("mirror request protocol = %s, want %s", req.URL.Scheme, scheme)
					}
					switch {
					case req.URL.Host == "blob.test":
						if req.URL.RawQuery != "signature=fixture" || req.Header.Get("Authorization") != "" {
							t.Error("cross-host blob redirect changed query or included authentication")
						}
						copy := req.Clone(req.Context())
						copy.URL.Path = "/v2/library/yaw-mirror-fixture/blobs/" + config.String()
						store.ServeHTTP(w, copy)
					case req.URL.Path == "/token":
						if req.URL.Host != host || req.URL.Scheme != "https" || req.URL.Query().Get("scope") != "repository:library/yaw-mirror-fixture:pull" {
							t.Errorf("unexpected token request: %s", req.URL)
						}
						fmt.Fprint(w, `{"token":"fixture"}`)
					case req.URL.Path == "/cache/v2/":
						w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="https://%s/token",service="fixture"`, host))
						w.WriteHeader(http.StatusUnauthorized)
					case req.URL.Path == "/cache/v2/library/yaw-mirror-fixture/blobs/"+config.String():
						w.Header().Set("Location", "redirected")
						w.WriteHeader(http.StatusTemporaryRedirect)
					case req.URL.Path == "/cache/v2/library/yaw-mirror-fixture/blobs/redirected":
						if req.Header.Get("Authorization") != "Bearer fixture" {
							t.Error("same-origin blob redirect lost authentication")
						}
						if scheme == "http" {
							w.Header().Set("Location", "https://"+host+"/blob-object")
							w.WriteHeader(http.StatusTemporaryRedirect)
							return
						}
						w.Header().Set("Location", "https://blob.test/object?signature=fixture")
						w.WriteHeader(http.StatusTemporaryRedirect)
					case req.URL.Path == "/blob-object":
						if req.URL.Scheme != "https" || req.Header.Get("Authorization") != "" {
							t.Error("cross-origin blob redirect changed scheme or included authentication")
						}
						w.Header().Set("Location", "https://blob.test/object?signature=fixture")
						w.WriteHeader(http.StatusTemporaryRedirect)
					case req.URL.Path == "/cache/v2/library/yaw-mirror-fixture/manifests/stable" && req.Header.Get("Authorization") == "Bearer fixture":
						http.StripPrefix("/cache", store).ServeHTTP(w, req)
					default:
						t.Errorf("unexpected fixture request: %s %s", req.Method, req.URL)
						w.WriteHeader(http.StatusNotFound)
					}
				})},
			}
			tag, err := imageTag(mirrorTestImage)
			if err != nil {
				t.Fatal(err)
			}
			got, err := resolver.resolve(t.Context(), tag, ocispec.Platform{OS: "linux", Architecture: "arm64"})
			if err != nil || got.config != config.String() {
				t.Fatalf("resolve = %+v, %v, want config %s", got, err, config)
			}
		})
	}
}

func TestScanDiscoversMirrorsForEachRound(t *testing.T) {
	t.Setenv(handoffEnv, "")
	oldImage := mirrorImage(t, "arm64", "old")
	newImage := mirrorImage(t, "arm64", "new")
	oldConfig, err := oldImage.ConfigName()
	if err != nil {
		t.Fatal(err)
	}
	newManifest, err := newImage.Digest()
	if err != nil {
		t.Fatal(err)
	}
	web := runningService("web", nil)
	monitor := runningService("monitor", map[string]string{monitorLabel: "true"})
	for _, service := range []*container.InspectResponse{&web, &monitor} {
		service.Config.Image = mirrorTestImage
		service.Image = oldConfig.String()
	}
	first := mirrorFixture(t, oldImage, mirrorImage(t, "amd64", "changed"))
	second := mirrorFixture(t, newImage)
	var probes []string
	base := remote.DefaultTransport
	remote.DefaultTransport = testHTTPTransport{http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/v2/" {
			probes = append(probes, req.URL.Host)
		}
		if req.URL.Host == "second.test" {
			second.ServeHTTP(w, req)
			return
		}
		first.ServeHTTP(w, req)
	})}
	t.Cleanup(func() { remote.DefaultTransport = base })

	infos, pulls, tags := 0, 0, 0
	app, logs := apiTestUpdater(t, func(w http.ResponseWriter, req *http.Request) {
		route := req.Method + " " + strings.TrimPrefix(req.URL.Path, "/v1.56")
		switch route {
		case "GET /info":
			infos++
			switch infos {
			case 1:
				fmt.Fprint(w, `{"RegistryConfig":{"Mirrors":["https://user:secret@invalid.test/", "https://first.test"]}}`)
			case 2:
				fmt.Fprint(w, `{"RegistryConfig":{"Mirrors":["https://second.test"]}}`)
			case 3:
				http.Error(w, "fixture failure", http.StatusInternalServerError)
			case 4:
				fmt.Fprint(w, `{"RegistryConfig":{"Mirrors":[]}}`)
			default:
				fmt.Fprint(w, `{}`)
			}
		case "GET /containers/json":
			writeContainerList(t, w, web, monitor)
		case "GET /containers/web/json":
			writeEngineJSON(t, w, web)
		case "GET /containers/monitor/json":
			writeEngineJSON(t, w, monitor)
		case "GET /images/" + oldConfig.String() + "/json":
			fmt.Fprint(w, `{"Os":"linux","Architecture":"arm64"}`)
		case "POST /images/create":
			pulls++
			q := req.URL.Query()
			if q.Get("fromImage") != "docker.io/library/yaw-mirror-fixture" || q.Get("tag") != newManifest.String() || q.Get("platform") != "linux/arm64" {
				t.Errorf("unexpected pull target: %v", q)
			}
			fmt.Fprintln(w, `{"status":"Downloaded image"}`)
		case "POST /images/index.docker.io/library/yaw-mirror-fixture@" + newManifest.String() + "/tag":
			tags++
			q := req.URL.Query()
			if q.Get("repo") != "docker.io/library/yaw-mirror-fixture" || q.Get("tag") != "stable" {
				t.Errorf("unexpected restored tag: %v", q)
			}
			w.WriteHeader(http.StatusCreated)
		case "POST /containers/create":
			// Stop the replacement after confirming pull and retag used the canonical image.
			http.Error(w, "fixture stops replacement", http.StatusConflict)
		default:
			t.Errorf("unexpected Engine request: %s", route)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	for i, host := range []string{"first.test", "second.test", "index.docker.io", "index.docker.io", "index.docker.io"} {
		probes = nil
		err := app.scan(t.Context())
		if (err != nil) != (i == 1) || infos != i+1 || !slices.Equal(probes, []string{host, host}) {
			t.Fatalf("round %d: scan=%v, info requests=%d, mirror probes=%v", i+1, err, infos, probes)
		}
	}
	if pulls != 1 || tags != 1 || !strings.Contains(logs.String(), `"monitor_only":true`) ||
		strings.Contains(logs.String(), "secret") || strings.Count(logs.String(), "registry mirror discovery failed") != 1 {
		t.Fatalf("pulls=%d tags=%d logs=%s", pulls, tags, logs)
	}
}

func TestMirrorDiscoveryDeadlineAndCancellation(t *testing.T) {
	for _, parentCanceled := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			t.Setenv(handoffEnv, "")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var listed bool
			app, logs := apiTestUpdater(t, func(w http.ResponseWriter, req *http.Request) {
				switch strings.TrimPrefix(req.URL.Path, "/v1.56") {
				case "/info":
					if parentCanceled {
						cancel()
					}
					<-req.Context().Done()
					// The in-memory transport can deliver the response even after cancellation.
					w.WriteHeader(http.StatusServiceUnavailable)
				case "/containers/json":
					listed = true
					writeContainerList(t, w)
				default:
					t.Errorf("unexpected Engine request: %s", req.URL.Path)
				}
			})
			start := time.Now()
			err := app.scan(ctx)
			if parentCanceled {
				if err != context.Canceled || listed {
					t.Fatalf("canceled scan: err=%v listed=%t", err, listed)
				}
			} else if err != nil || !listed || time.Since(start) != 5*time.Second || !strings.Contains(logs.String(), "registry mirror discovery failed") {
				t.Fatalf("discovery timeout: err=%v listed=%t elapsed=%s logs=%s", err, listed, time.Since(start), logs)
			}
		})
	}
}
