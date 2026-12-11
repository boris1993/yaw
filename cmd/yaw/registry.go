package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/distribution/reference"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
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
