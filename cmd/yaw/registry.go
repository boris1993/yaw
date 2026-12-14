package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/distribution/reference"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

type remoteImage struct {
	pinned, manifest, config string
}

type imageRegistry interface {
	resolve(context.Context, name.Tag, ocispec.Platform) (remoteImage, error)
}

type anonymousRegistry struct {
	transport http.RoundTripper
	mirrors   []registryMirror
}

type registryMirror struct {
	endpoint *url.URL
	registry name.Registry
}

var errPinned = errors.New("image reference is pinned")

func imageTag(raw string) (name.Tag, error) {
	parsed, err := reference.ParseAnyReference(raw)
	if err != nil {
		return name.Tag{}, err
	}
	if _, pinned := parsed.(reference.Digested); pinned {
		return name.Tag{}, errPinned
	}
	// The parser also accepts sha256:<tag> as a repository and tag. Docker
	// supplies this unqualified prefix for image IDs, so fail on invalid IDs.
	if strings.HasPrefix(raw, "sha256:") {
		return name.Tag{}, reference.ErrDigestInvalidFormat
	}
	return name.NewTag(raw)
}

func (r anonymousRegistry) resolve(ctx context.Context, tag name.Tag, platform ocispec.Platform) (remoteImage, error) {
	if tag.RegistryStr() != name.DefaultRegistry || len(r.mirrors) == 0 {
		return r.resolveEndpoint(ctx, tag, platform)
	}

	var failures []error
	for i, mirror := range r.mirrors {
		if err := ctx.Err(); err != nil {
			return remoteImage{}, err
		}
		attemptCtx := ctx
		cancel := func() {}
		if deadline, ok := ctx.Deadline(); ok {
			remaining := len(r.mirrors) - i + 1 // Reserve time for Docker Hub as well.
			attemptCtx, cancel = context.WithTimeout(ctx, time.Until(deadline)/time.Duration(remaining))
		}
		base := r.transport
		if base == nil {
			base = remote.DefaultTransport
		}
		resolver := anonymousRegistry{transport: mirrorTransport{
			base: base, endpoint: mirror.endpoint, logicalHost: mirror.registry.RegistryStr(),
		}}
		query := mirror.registry.Repo(tag.RepositoryStr()).Tag(tag.TagStr())
		image, err := resolver.resolveEndpoint(attemptCtx, query, platform)
		cancel()
		if ctx.Err() != nil {
			return remoteImage{}, ctx.Err()
		}
		if err == nil {
			image.pinned = tag.Context().Digest(image.manifest).Name()
			return image, nil
		}
		failures = append(failures, fmt.Errorf("mirror %s: %s", mirror.endpoint.Host, registryErrorReason(err)))
	}

	image, err := r.resolveEndpoint(ctx, tag, platform)
	if ctx.Err() != nil {
		return remoteImage{}, ctx.Err()
	}
	if err != nil {
		return remoteImage{}, errors.Join(append(failures, fmt.Errorf("Docker Hub: %s", registryErrorReason(err)))...)
	}
	return image, nil
}

func (r anonymousRegistry) resolveEndpoint(ctx context.Context, tag name.Tag, platform ocispec.Platform) (remoteImage, error) {
	requested := v1.Platform{
		OS: platform.OS, Architecture: platform.Architecture,
		Variant: platform.Variant, OSVersion: platform.OSVersion, OSFeatures: platform.OSFeatures,
	}
	options := []remote.Option{remote.WithContext(ctx), remote.WithAuth(authn.Anonymous), remote.WithPlatform(requested)}
	if r.transport != nil {
		options = append(options, remote.WithTransport(r.transport))
	}
	image, err := remote.Image(tag, options...)
	if err != nil {
		return remoteImage{}, err
	}
	digest, err := image.Digest()
	if err != nil {
		return remoteImage{}, err
	}
	manifest, err := image.Manifest()
	if err != nil {
		return remoteImage{}, err
	}
	config, err := image.ConfigFile()
	if err != nil {
		return remoteImage{}, err
	}
	if config.OS != requested.OS || config.Architecture != requested.Architecture ||
		(requested.Variant != "" && config.Variant != "" && config.Variant != requested.Variant) {
		return remoteImage{}, fmt.Errorf("registry image does not match %s/%s/%s", requested.OS, requested.Architecture, requested.Variant)
	}
	return remoteImage{
		pinned:   tag.Context().Digest(digest.String()).Name(),
		manifest: digest.String(), config: manifest.Config.Digest.String(),
	}, nil
}

func registryMirrors(entries []string, log *slog.Logger) []registryMirror {
	var mirrors []registryMirror
	for i, entry := range entries {
		endpoint, err := url.Parse(entry)
		if err != nil || endpoint.Hostname() == "" || (endpoint.Scheme != "https" && endpoint.Scheme != "http") ||
			endpoint.User != nil || endpoint.ForceQuery || endpoint.RawQuery != "" || endpoint.Fragment != "" {
			log.Warn("registry mirror skipped", "position", i+1, "reason", "invalid mirror URL")
			continue
		}
		// Keep the library's registry identity separate from real token and redirect URLs.
		logicalHost := "registry-mirror.invalid"
		if strings.EqualFold(endpoint.Hostname(), logicalHost) {
			logicalHost = "registry-mirror-alt.invalid"
		}
		var options []name.Option
		if endpoint.Scheme == "http" {
			options = append(options, name.Insecure)
		}
		registry, _ := name.NewRegistry(logicalHost, options...) // Both internal names are valid.
		mirrors = append(mirrors, registryMirror{endpoint: endpoint, registry: registry})
	}
	return mirrors
}

func registryErrorReason(err error) string {
	var networkErr net.Error
	var responseErr *transport.Error
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &networkErr) && networkErr.Timeout():
		return "timed out"
	case errors.As(err, &responseErr):
		return fmt.Sprintf("HTTP %d", responseErr.StatusCode)
	case errdefs.IsUnauthorized(err), errdefs.IsPermissionDenied(err):
		return "access denied"
	case errdefs.IsNotFound(err):
		return "not found"
	default:
		return "request or image resolution failed"
	}
}

type mirrorTransport struct {
	base        http.RoundTripper
	endpoint    *url.URL
	logicalHost string
}

func (t mirrorTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != t.logicalHost {
		return t.base.RoundTrip(req)
	}
	// The library may probe both protocols for local hosts. Only send the configured one.
	if req.URL.Scheme != t.endpoint.Scheme {
		return nil, errors.New("registry mirror probe uses a different protocol")
	}
	wire := req.Clone(req.Context())
	wire.Host, wire.URL.Host = t.endpoint.Host, t.endpoint.Host
	if req.Response == nil {
		prefix := strings.TrimRight(t.endpoint.EscapedPath(), "/")
		wire.URL.RawPath = prefix + req.URL.EscapedPath()
		wire.URL.Path, _ = url.PathUnescape(wire.URL.RawPath) // EscapedPath returned valid escapes.
	}
	resp, err := t.base.RoundTrip(wire)
	if err != nil {
		return nil, err
	}
	if location := resp.Header.Get("Location"); resp.StatusCode/100 == 3 && location != "" {
		// net/http follows redirects relative to the logical request, so rebase against the wire URL.
		if target, err := wire.URL.Parse(location); err == nil {
			if target.Scheme == t.endpoint.Scheme && strings.EqualFold(target.Host, t.endpoint.Host) {
				target.Host = t.logicalHost // Preserve registry authentication on same-origin redirects.
			}
			resp.Header.Set("Location", target.String())
		}
	}
	return resp, nil
}
