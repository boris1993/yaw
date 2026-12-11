package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

func TestDockerReplacementPreservesDataAndPublishedPort(t *testing.T) {
	dockerContext := os.Getenv("YAW_DOCKER_TEST_CONTEXT")
	if dockerContext == "" {
		t.Skip("set YAW_DOCKER_TEST_CONTEXT to run against a local Docker daemon")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()

	docker := func(args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, "docker", append([]string{"--context", dockerContext}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	host := docker("context", "inspect", dockerContext, "--format", "{{.Endpoints.docker.Host}}")
	if !strings.HasPrefix(host, "unix://") {
		t.Fatalf("this test requires a local Unix socket, got %q", host)
	}
	engine, err := client.New(client.WithHost(host))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = engine.Close() })
	app := &updater{
		engine: engine, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		cfg: settings{observation: 100 * time.Millisecond},
	}

	const base = "busybox:1.37"
	if err := exec.CommandContext(ctx, "docker", "--context", dockerContext, "image", "inspect", base).Run(); err != nil {
		docker("pull", base)
	}

	fixture := "yaw-test-" + nonce()[:12]
	tag := fixture + ":stable"
	label := "io.yaw.test.fixture=" + fixture
	var volume string
	t.Cleanup(func() {
		cleanup, done := context.WithTimeout(context.Background(), 30*time.Second)
		defer done()
		run := func(args ...string) (string, error) {
			out, err := exec.CommandContext(cleanup, "docker", append([]string{"--context", dockerContext}, args...)...).CombinedOutput()
			return string(out), err
		}
		ids, err := run("ps", "-aq", "--filter", "label="+label)
		if err != nil {
			t.Errorf("list owned test containers: %v\n%s", err, ids)
		} else if owned := strings.Fields(ids); len(owned) > 0 {
			if out, err := run(append([]string{"rm", "-fv"}, owned...)...); err != nil {
				t.Errorf("remove owned test containers: %v\n%s", err, out)
			}
		}
		// A successful replacement leaves the previously anonymous volume named.
		if volume != "" {
			if _, err := run("volume", "inspect", volume); err == nil {
				if out, err := run("volume", "rm", volume); err != nil {
					t.Errorf("remove owned test volume: %v\n%s", err, out)
				}
			}
		}
		if _, err := run("image", "inspect", tag); err == nil {
			if out, err := run("image", "rm", tag); err != nil {
				t.Errorf("remove owned test image tag: %v\n%s", err, out)
			}
		}
	})

	docker("tag", base, tag)
	id := docker("run", "-d", "--name", fixture, "--label", label, "--env", "APP_MODE=test",
		"--restart", "unless-stopped", "--stop-timeout", "1", "--volume", "/data",
		"--publish", "127.0.0.1::8080", tag, "httpd", "-f", "-p", "8080", "-h", "/data")
	old, err := app.inspect(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range old.Mounts {
		if m.Destination == "/data" {
			volume = m.Name
		}
	}
	if volume == "" {
		t.Fatal("fixture has no data volume")
	}
	docker("exec", id, "sh", "-c", "echo before-update > /data/state")
	published := docker("port", id, "8080/tcp")
	oldImage, err := engine.ImageInspect(ctx, old.Image)
	if err != nil {
		t.Fatal(err)
	}

	// Move the same tag to a new local image. No test images are pushed.
	docker("commit", "--pause=false", "--change", "LABEL io.yaw.test.revision=2", id, tag)
	probe := docker("create", "--label", label, tag)
	next, err := app.inspect(ctx, probe)
	if err != nil {
		t.Fatal(err)
	}
	docker("rm", "-v", probe)
	target := targetImage{
		remoteImage: remoteImage{config: next.Image},
		platform:    ocispec.Platform{OS: oldImage.Os, Architecture: oldImage.Architecture, Variant: oldImage.Variant},
	}
	if next.ImageManifestDescriptor != nil {
		target.manifest = next.ImageManifestDescriptor.Digest.String()
	}
	opts, err := prepare(old, oldImage.InspectResponse, nil, target)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.replace(ctx, old, opts, target); err != nil {
		t.Fatal(err)
	}

	current, err := app.inspect(ctx, fixture)
	if err != nil {
		t.Fatal(err)
	}
	if current.ID == old.ID || current.Image == old.Image || !imageMatches(current, target) || !running(current) {
		t.Fatalf("expected a running replacement with the new image: id=%s image=%s", current.ID, current.Image)
	}
	if current.Config.Image != tag || !slices.Contains(current.Config.Env, "APP_MODE=test") ||
		!slices.Equal(current.Config.Cmd, old.Config.Cmd) || current.HostConfig.RestartPolicy.Name != "unless-stopped" {
		t.Fatal("replacement lost its tag, environment, command, or restart policy")
	}
	if !slices.ContainsFunc(current.Mounts, func(mount container.MountPoint) bool {
		return mount.Destination == "/data" && mount.Name == volume
	}) {
		t.Fatalf("replacement did not reuse volume %s", volume)
	}
	if got := docker("port", fixture, "8080/tcp"); got != published {
		t.Fatalf("published port changed from %q to %q", published, got)
	}
	if got := docker("exec", fixture, "wget", "-qO-", "http://127.0.0.1:8080/state"); got != "before-update" {
		t.Fatalf("response from the preserved volume after replacement: %q", got)
	}
}
