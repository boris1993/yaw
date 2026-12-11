package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

func TestFlagsUseWholeHours(t *testing.T) {
	cfg, err := flags(nil, io.Discard)
	if err != nil || cfg.once || cfg.interval != 24*time.Hour {
		t.Fatalf("defaults = %+v, %v", cfg, err)
	}
	cfg, err = flags([]string{"--run-once", "--label-enable", "--interval-hours", "1"}, io.Discard)
	if err != nil || !cfg.once || !cfg.labelOnly || cfg.interval != time.Hour {
		t.Fatalf("explicit options = %+v, %v", cfg, err)
	}
	for _, value := range []string{"0", "-1", "1.5", "9223372036854775807"} {
		if _, err := flags([]string{"--interval-hours", value}, io.Discard); err == nil {
			t.Fatalf("invalid interval %q accepted", value)
		}
	}
}

func TestRunningExcludesPausedAndRestarting(t *testing.T) {
	for _, c := range []container.State{
		{}, {Running: true, Paused: true}, {Running: true, Restarting: true},
	} {
		if running(container.InspectResponse{State: &c}) {
			t.Fatalf("unexpected running candidate %+v", c)
		}
	}
}

func TestPreserveVolumesDoesNotCopyIntoAnonymousVolume(t *testing.T) {
	host := &container.HostConfig{
		Binds: []string{"existing:/named:ro", "/host:/bind"},
		Mounts: []mount.Mount{{Type: mount.TypeVolume, Target: "/explicit",
			VolumeOptions: &mount.VolumeOptions{Subpath: "folder"}}},
	}
	volumes := []container.MountPoint{
		{Type: mount.TypeVolume, Name: "existing", Destination: "/named", Driver: "local"},
		{Type: mount.TypeVolume, Name: "random-id", Destination: "/anonymous", Driver: "local", RW: true},
		{Type: mount.TypeVolume, Name: "third", Destination: "/explicit", Driver: "local", RW: true},
	}
	if err := preserveVolumes(volumes, host); err != nil {
		t.Fatal(err)
	}
	if len(host.Binds) != 1 || host.Binds[0] != "/host:/bind" || len(host.Mounts) != 3 {
		t.Fatalf("unexpected mounts %+v %+v", host.Binds, host.Mounts)
	}
	for _, m := range host.Mounts {
		if m.Source == "" || m.VolumeOptions == nil || !m.VolumeOptions.NoCopy {
			t.Fatalf("can overwrite existing volume data: %+v", m)
		}
		if m.Target == "/named" && !m.ReadOnly {
			t.Fatal("lost read-only mode")
		}
		if m.Target == "/explicit" && m.VolumeOptions.Subpath != "folder" {
			t.Fatal("lost volume subpath")
		}
	}
}

func TestImageTagTracksOnlyValidTags(t *testing.T) {
	id := strings.Repeat("a", 64)
	for _, tc := range []struct {
		input  string
		want   string
		pinned bool
	}{
		{input: "nginx", want: "index.docker.io/library/nginx:latest"},
		{input: "registry.test:5000/team/web:stable", want: "registry.test:5000/team/web:stable"},
		{input: "registry.test/web:stable@sha256:" + id, pinned: true},
		{input: "sha256:" + id, pinned: true},
		{input: id, pinned: true},
		{input: "registry.test/web@sha256:broken"},
		{input: "sha256:broken"},
	} {
		t.Run(tc.input, func(t *testing.T) {
			tag, err := imageTag(tc.input)
			switch {
			case tc.want != "":
				if err != nil || tag.Name() != tc.want {
					t.Fatalf("got %s, %v, want %s", tag.Name(), err, tc.want)
				}
			case tc.pinned:
				if !errors.Is(err, errPinned) {
					t.Fatalf("got %v, want fixed image classification", err)
				}
			default:
				if err == nil || errors.Is(err, errPinned) {
					t.Fatalf("got %v, want invalid reference error", err)
				}
			}
		})
	}
}

func TestRegistryResolvesTheRequestedPlatform(t *testing.T) {
	transport := testHTTPTransport{registry.New()}
	ref, err := name.NewTag("registry.test/fixture:current")
	if err != nil {
		t.Fatal(err)
	}
	makeImage := func(arch string) v1.Image {
		cfg, err := empty.Image.ConfigFile()
		if err != nil {
			t.Fatal(err)
		}
		cfg = cfg.DeepCopy()
		cfg.OS, cfg.Architecture = "linux", arch
		img, err := mutate.ConfigFile(empty.Image, cfg)
		if err != nil {
			t.Fatal(err)
		}
		return img
	}
	amd64 := makeImage("amd64")
	arm64 := makeImage("arm64")
	index := mutate.AppendManifests(empty.Index,
		mutate.IndexAddendum{Add: amd64, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "amd64"}}},
		mutate.IndexAddendum{Add: arm64, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "arm64"}}},
	)
	if err := remote.WriteIndex(ref, index, remote.WithTransport(transport)); err != nil {
		t.Fatal(err)
	}
	got, err := (anonymousRegistry{transport: transport}).resolve(context.Background(), ref, ocispec.Platform{OS: "linux", Architecture: "arm64"})
	if err != nil {
		t.Fatal(err)
	}
	want, err := arm64.Digest()
	if err != nil || got.manifest != want.String() {
		t.Fatalf("selected manifest = %s, want %s (err %v)", got.manifest, want, err)
	}
}

type testHTTPTransport struct {
	handler http.Handler
}

func (t testHTTPTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	result := httptest.NewRecorder()
	if req.Body == nil {
		req = req.Clone(req.Context())
		req.Body = http.NoBody
	}
	t.handler.ServeHTTP(result, req)
	response := result.Result()
	response.Request = req
	return response, nil
}

func TestReplaceLeavesOldContainerUntouchedIfNameMoved(t *testing.T) {
	var calls []string
	handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		route := req.Method + " " + strings.TrimPrefix(req.URL.Path, "/v1.56")
		calls = append(calls, route)
		switch route {
		case "POST /containers/create":
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"Id":"staged"}`)
		case "GET /containers/staged/json":
			fmt.Fprint(w, `{"Id":"staged","Image":"sha256:candidate","Config":{}}`)
		case "GET /containers/service/json":
			fmt.Fprint(w, `{"Id":"different","State":{"Running":true}}`)
		case "DELETE /containers/staged":
			if req.URL.Query().Get("v") == "1" {
				t.Error("staged container deletion requested volume removal")
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected Engine action %s", route)
			http.Error(w, "unexpected action", http.StatusInternalServerError)
		}
	})
	engine, err := client.New(
		client.WithHost("tcp://engine.test:2375"),
		client.WithAPIVersion("1.56"),
		client.WithHTTPClient(&http.Client{Transport: testHTTPTransport{handler}}),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	u := &updater{engine: engine, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	old := container.InspectResponse{ID: "original", Name: "/service", State: &container.State{Running: true}}
	opts := client.ContainerCreateOptions{Config: &container.Config{Image: "example:current"}}
	target := targetImage{remoteImage: remoteImage{config: "sha256:candidate"}}
	err = u.replace(context.Background(), old, opts, target)
	if !errors.Is(err, errTargetChanged) {
		t.Fatalf("replace: got %v, want errTargetChanged", err)
	}
	want := []string{"POST /containers/create", "GET /containers/staged/json", "GET /containers/service/json", "DELETE /containers/staged"}
	if !slices.Equal(calls, want) {
		t.Fatalf("Engine calls = %v, want %v", calls, want)
	}
}
