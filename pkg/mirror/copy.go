/*
Copyright © 2026 SUSE LLC
SPDX-License-Identifier: Apache-2.0

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package mirror

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/partial"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"go.yaml.in/yaml/v3"
)

const (
	// ChartConfigMediaType and ChartLayerMediaType are the media types of a Helm chart in an OCI registry.
	ChartConfigMediaType types.MediaType = "application/vnd.cncf.helm.config.v1+json"
	ChartLayerMediaType  types.MediaType = "application/vnd.cncf.helm.chart.content.v1.tar+gzip"
)

// PullChart fetches a chart of an HTTP(S) repository into dir and returns the path of its archive (.tgz).
type PullChart func(ctx context.Context, c Chart, dir string) (string, error)

// Options of a copy.
type Options struct {
	// PlainHTTP: the registry to mirror into speaks HTTP without TLS.
	PlainHTTP bool
	// InsecureSkipVerify: its certificate is not verified.
	InsecureSkipVerify bool
	// Username and Password for the registry to mirror into; empty: the default keychain (docker config).
	Username string
	Password string
	// Pull fetches the charts of HTTP(S) repositories. Required when the plan has such charts.
	Pull PullChart
	// Log reports each copy.
	Log func(format string, args ...any)
}

// Copy copies every image and chart of the plan into the registry. An image keeps all its platforms (an index is
// copied whole). It stops at the first failure and says which item failed.
func (p *Plan) Copy(ctx context.Context, o Options) error {
	logf := o.Log
	if logf == nil {
		logf = func(string, ...any) {}
	}
	dstOpts := o.destinationOptions(ctx)
	srcOpts := []remote.Option{remote.WithAuthFromKeychain(authn.DefaultKeychain), remote.WithContext(ctx)}

	for i, img := range p.Images {
		logf("[%d/%d] %s: %s -> %s", i+1, len(p.Images), img.What, img.Source, img.Destination)
		if err := copyArtifact(img.Source, img.Destination, o.PlainHTTP, srcOpts, dstOpts); err != nil {
			return fmt.Errorf("copying %s %s: %w", img.What, img.Source, err)
		}
	}

	var tmp string
	var err error
	defer func() {
		if tmp != "" {
			_ = os.RemoveAll(tmp)
		}
	}()
	for i, c := range p.Charts {
		logf("[%d/%d] chart %s: %s -> %s", i+1, len(p.Charts), c.Name, c.Source, c.Destination)
		if c.OCI {
			if err := copyArtifact(c.Source, c.Destination, o.PlainHTTP, srcOpts, dstOpts); err != nil {
				return fmt.Errorf("copying chart %s: %w", c.Name, err)
			}
			continue
		}
		if o.Pull == nil {
			return fmt.Errorf("chart %s comes from an HTTP repository and nothing can pull it", c.Name)
		}
		if tmp == "" {
			if tmp, err = os.MkdirTemp("", "release-mirror-"); err != nil {
				return err
			}
		}
		dir, err := os.MkdirTemp(tmp, "chart-")
		if err != nil {
			return err
		}
		archive, err := o.Pull(ctx, c, dir)
		if err != nil {
			return fmt.Errorf("pulling chart %s: %w", c.Name, err)
		}
		if err := PushChart(archive, c.Destination, o.PlainHTTP, dstOpts); err != nil {
			return fmt.Errorf("pushing chart %s: %w", c.Name, err)
		}
	}
	return nil
}

func (o Options) destinationOptions(ctx context.Context) []remote.Option {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if o.InsecureSkipVerify {
		if transport.TLSClientConfig == nil {
			transport.TLSClientConfig = &tls.Config{}
		}
		transport.TLSClientConfig.InsecureSkipVerify = true //nolint:gosec // G402: asked for by the user for the registry to mirror into
	}
	opts := []remote.Option{remote.WithTransport(transport), remote.WithContext(ctx)}
	if o.Username != "" {
		opts = append(opts, remote.WithAuth(&authn.Basic{Username: o.Username, Password: o.Password}))
	} else {
		opts = append(opts, remote.WithAuthFromKeychain(authn.DefaultKeychain))
	}
	return opts
}

func destinationRef(dst string, plainHTTP bool) (name.Reference, error) {
	if plainHTTP {
		return name.ParseReference(dst, name.Insecure)
	}
	return name.ParseReference(dst)
}

// copyArtifact copies an image, an index or any OCI artifact (a chart) from src to dst.
func copyArtifact(src, dst string, plainHTTP bool, srcOpts, dstOpts []remote.Option) error {
	srcRef, err := name.ParseReference(src)
	if err != nil {
		return err
	}
	dstRef, err := destinationRef(dst, plainHTTP)
	if err != nil {
		return err
	}
	desc, err := remote.Get(srcRef, srcOpts...)
	if err != nil {
		return err
	}
	if desc.MediaType.IsIndex() {
		idx, err := desc.ImageIndex()
		if err != nil {
			return err
		}
		return remote.WriteIndex(dstRef, idx, dstOpts...)
	}
	img, err := desc.Image()
	if err != nil {
		return err
	}
	return remote.Write(dstRef, img, dstOpts...)
}

// PushChart pushes a chart archive (.tgz) as an OCI chart, as `helm push` writes it: the configuration is the
// chart's Chart.yaml as JSON, the one layer the archive.
func PushChart(archive, dst string, plainHTTP bool, opts []remote.Option) error {
	content, err := os.ReadFile(archive)
	if err != nil {
		return err
	}
	meta, err := chartMetadata(content)
	if err != nil {
		return fmt.Errorf("%s: %w", archive, err)
	}
	img, err := chartArtifact(meta, content)
	if err != nil {
		return err
	}
	ref, err := destinationRef(dst, plainHTTP)
	if err != nil {
		return err
	}
	return remote.Write(ref, img, opts...)
}

// chartMetadata returns the Chart.yaml of a chart archive as JSON.
func chartMetadata(archive []byte) ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, fmt.Errorf("not a gzip archive: %w", err)
	}
	tr := tar.NewReader(zr)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil, errors.New("no Chart.yaml in the archive")
		}
		if err != nil {
			return nil, err
		}
		if path.Base(h.Name) != "Chart.yaml" || strings.Count(strings.Trim(h.Name, "/"), "/") != 1 {
			continue
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			return nil, err
		}
		var meta map[string]any
		if err := yaml.Unmarshal(data, &meta); err != nil {
			return nil, fmt.Errorf("reading Chart.yaml: %w", err)
		}
		if meta["name"] == nil || meta["version"] == nil {
			return nil, errors.New("the Chart.yaml of the archive names no chart or version")
		}
		return json.Marshal(meta)
	}
}

type chartImage struct {
	config, layer, manifest []byte
	configHash, layerHash   v1.Hash
}

func chartArtifact(config, layer []byte) (v1.Image, error) {
	c := &chartImage{config: config, layer: layer}
	var err error
	if c.configHash, _, err = v1.SHA256(bytes.NewReader(config)); err != nil {
		return nil, err
	}
	if c.layerHash, _, err = v1.SHA256(bytes.NewReader(layer)); err != nil {
		return nil, err
	}
	m := v1.Manifest{
		SchemaVersion: 2,
		MediaType:     types.OCIManifestSchema1,
		Config:        v1.Descriptor{MediaType: ChartConfigMediaType, Size: int64(len(config)), Digest: c.configHash},
		Layers:        []v1.Descriptor{{MediaType: ChartLayerMediaType, Size: int64(len(layer)), Digest: c.layerHash}},
	}
	if c.manifest, err = json.Marshal(m); err != nil {
		return nil, err
	}
	return partial.CompressedToImage(c)
}

func (c *chartImage) RawConfigFile() ([]byte, error)      { return c.config, nil }
func (c *chartImage) MediaType() (types.MediaType, error) { return types.OCIManifestSchema1, nil }
func (c *chartImage) RawManifest() ([]byte, error)        { return c.manifest, nil }

func (c *chartImage) LayerByDigest(h v1.Hash) (partial.CompressedLayer, error) {
	switch h {
	case c.layerHash:
		return static.NewLayer(c.layer, ChartLayerMediaType), nil
	case c.configHash:
		return static.NewLayer(c.config, ChartConfigMediaType), nil
	default:
		return nil, fmt.Errorf("no blob %s in the chart", h)
	}
}
