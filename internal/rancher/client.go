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

// Package rancher is a small client of the Rancher API: it creates an imported cluster and fetches the manifest
// that registers the cluster's agent with Rancher. It never logs or returns the API token or the cluster's
// registration token.
package rancher

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	// Namespace is where Rancher keeps provisioning clusters, also imported ones.
	Namespace = "fleet-default"

	provisioningClusters = "/v1/provisioning.cattle.io.clusters"
	registrationTokens   = "/v3/clusterregistrationtokens" //nolint:gosec // an API path, not a credential
	descriptionKey       = "field.cattle.io/description"

	maxBody = 8 << 20
)

var (
	// ErrClusterExists is returned when a cluster of the name exists in Rancher and may not be used.
	ErrClusterExists = errors.New("cluster exists in Rancher")

	importPath = regexp.MustCompile(`/v3/import/[^/?#\s"']+`)
)

// Client talks to one Rancher server with one API token.
type Client struct {
	base  *url.URL
	token string
	http  *http.Client

	retries      int
	retryBackoff time.Duration
	pollInterval time.Duration
	pollTimeout  time.Duration

	mu      sync.Mutex
	secrets []string
}

// Option configures a Client.
type Option func(*Client) error

// WithCACert trusts the PEM certificate authority for the Rancher server.
func WithCACert(pemData []byte) Option {
	return func(c *Client) error {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemData) {
			return errors.New("no PEM certificate found in the CA file")
		}
		transport(c).TLSClientConfig.RootCAs = pool
		return nil
	}
}

// WithInsecureSkipTLSVerify does not verify the certificate of the Rancher server.
func WithInsecureSkipTLSVerify() Option {
	return func(c *Client) error {
		transport(c).TLSClientConfig.InsecureSkipVerify = true //nolint:gosec // explicit user setting
		return nil
	}
}

// WithTiming sets the request timeout, the number of attempts of a request that failed for a transient reason
// with the pause between them, and how long and how often a state is polled.
func WithTiming(request time.Duration, retries int, backoff, pollInterval, pollTimeout time.Duration) Option {
	return func(c *Client) error {
		c.http.Timeout = request
		c.retries = retries
		c.retryBackoff = backoff
		c.pollInterval = pollInterval
		c.pollTimeout = pollTimeout
		return nil
	}
}

func transport(c *Client) *http.Transport {
	t, ok := c.http.Transport.(*http.Transport)
	if !ok {
		t = http.DefaultTransport.(*http.Transport).Clone()
		c.http.Transport = t
	}
	if t.TLSClientConfig == nil {
		t.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	return t
}

// New returns a client of the Rancher server at rawURL (https) that authenticates with the API token.
func New(rawURL, token string, opts ...Option) (*Client, error) {
	u, err := url.Parse(strings.TrimSuffix(rawURL, "/"))
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, fmt.Errorf("the Rancher URL must be an https URL")
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, errors.New("the Rancher API token is empty")
	}
	if strings.ContainsAny(token, " \t\r\n") {
		return nil, errors.New("the Rancher API token holds white space")
	}

	t := http.DefaultTransport.(*http.Transport).Clone()
	t.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	c := &Client{
		base:  u,
		token: token,
		http: &http.Client{
			Timeout:   30 * time.Second,
			Transport: t,
			// The token must not follow a redirect to another host.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		retries:      3,
		retryBackoff: 2 * time.Second,
		pollInterval: 2 * time.Second,
		pollTimeout:  3 * time.Minute,
		secrets:      []string{token},
	}
	for _, o := range opts {
		if err := o(c); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// URL is the address of the Rancher server, for messages.
func (c *Client) URL() string {
	return c.base.String()
}

// addSecret records a value that must never appear in an error.
func (c *Client) addSecret(s string) {
	if s == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.secrets = append(c.secrets, s)
}

// Redact removes the API token, every registration token seen and every import path from s.
func (c *Client) Redact(s string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, secret := range c.secrets {
		s = strings.ReplaceAll(s, secret, "<redacted>")
	}
	return importPath.ReplaceAllString(s, "/v3/import/<redacted>")
}

// apiError is a Rancher answer with an unexpected status.
type apiError struct {
	method, path string
	status       int
	code         string
	message      string
}

func (e *apiError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s: HTTP %d", e.method, e.path, e.status)
	if e.code != "" {
		fmt.Fprintf(&b, " %s", e.code)
	}
	if e.message != "" {
		fmt.Fprintf(&b, ": %s", e.message)
	}
	switch e.status {
	case http.StatusUnauthorized:
		b.WriteString(" (the API token was refused: expired, deleted or not a Rancher API token)")
	case http.StatusForbidden:
		b.WriteString(" (the API token lacks a right, see the rights listed in docs/rancher-registration.md)")
	}
	return b.String()
}

func statusOf(err error) int {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.status
	}
	return 0
}

// do sends one request, with retries on transport errors and 5xx answers. A 2xx answer's body is returned. path is
// relative to the server URL.
func (c *Client) do(ctx context.Context, method, path string, body any) ([]byte, error) {
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return nil, err
		}
	}

	var lastErr error
	for attempt := 1; attempt <= max(c.retries, 1); attempt++ {
		if attempt > 1 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(c.retryBackoff * time.Duration(attempt-1)):
			}
		}
		data, retry, err := c.once(ctx, method, path, payload)
		if err == nil {
			return data, nil
		}
		lastErr = err
		if !retry {
			break
		}
	}
	return nil, lastErr
}

func (c *Client) once(ctx context.Context, method, path string, payload []byte) (data []byte, retry bool, err error) {
	target := *c.base
	rel, err := url.Parse(path)
	if err != nil {
		return nil, false, err
	}
	target.Path = strings.TrimSuffix(c.base.Path, "/") + rel.Path
	target.RawQuery = rel.RawQuery
	shown := importPath.ReplaceAllString(rel.Path, "/v3/import/<redacted>")

	var reader io.Reader
	if payload != nil {
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, target.String(), reader)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		// A url.Error holds the whole URL: the import path would carry the registration token.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, ctx.Err() == nil, fmt.Errorf("%s %s: Rancher at %s does not answer: %w", method, shown, c.base.Host, err)
	}
	defer func() { _ = resp.Body.Close() }()

	data, err = io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, true, fmt.Errorf("%s %s: reading the answer: %w", method, shown, err)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return data, false, nil
	}

	ae := &apiError{method: method, path: shown, status: resp.StatusCode}
	var answer struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if json.Unmarshal(data, &answer) == nil {
		ae.code = answer.Code
		ae.message = truncate(answer.Message, 300)
	}
	return nil, resp.StatusCode >= 500, ae
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// ProvisioningCluster is the part of Rancher's provisioning cluster the client reads.
type ProvisioningCluster struct {
	Metadata struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"metadata"`
	Spec struct {
		RKEConfig json.RawMessage `json:"rkeConfig,omitempty"`
	} `json:"spec"`
	Status struct {
		ClusterName string `json:"clusterName"`
		Ready       bool   `json:"ready"`
	} `json:"status"`
}

// Imported says Rancher does not provision the cluster's machines.
func (p *ProvisioningCluster) Imported() bool {
	raw := strings.TrimSpace(string(p.Spec.RKEConfig))
	return raw == "" || raw == "null"
}

// GetCluster reads the provisioning cluster of the name. found is false when there is none, or none the API
// token may see: Rancher answers a standard user 403 Forbidden for a cluster in fleet-default it does not own,
// whether or not one exists (seen in the lab, L65), and lists only the user's own clusters. A cluster of that name
// owned by someone else then makes the create fail with a conflict.
func (c *Client) GetCluster(ctx context.Context, name string) (cluster *ProvisioningCluster, found bool, err error) {
	data, err := c.do(ctx, http.MethodGet, clusterPath(name), nil)
	if statusOf(err) == http.StatusNotFound {
		return nil, false, nil
	}
	if statusOf(err) == http.StatusForbidden {
		return c.findCluster(ctx, name)
	}
	if err != nil {
		return nil, false, err
	}
	cluster = &ProvisioningCluster{}
	if err = json.Unmarshal(data, cluster); err != nil {
		return nil, false, fmt.Errorf("reading cluster %s: %w", name, err)
	}
	return cluster, true, nil
}

// findCluster looks for the cluster in the list of the clusters the API token may see.
func (c *Client) findCluster(ctx context.Context, name string) (*ProvisioningCluster, bool, error) {
	data, err := c.do(ctx, http.MethodGet, provisioningClusters+"/"+Namespace, nil)
	if err != nil {
		return nil, false, err
	}
	var list struct {
		Data []ProvisioningCluster `json:"data"`
	}
	if err = json.Unmarshal(data, &list); err != nil {
		return nil, false, fmt.Errorf("reading the clusters of %s: %w", Namespace, err)
	}
	for i := range list.Data {
		if list.Data[i].Metadata.Name == name {
			return &list.Data[i], true, nil
		}
	}
	return nil, false, nil
}

// CreateImportedCluster creates a provisioning cluster with no machine configuration: Rancher's "Import Existing".
func (c *Client) CreateImportedCluster(ctx context.Context, name, description string, labels map[string]string) error {
	metadata := map[string]any{"name": name, "namespace": Namespace}
	if len(labels) > 0 {
		metadata["labels"] = labels
	}
	if description != "" {
		metadata["annotations"] = map[string]string{descriptionKey: description}
	}
	body := map[string]any{
		"type":     "provisioning.cattle.io.cluster",
		"metadata": metadata,
		"spec":     map[string]any{},
	}
	_, err := c.do(ctx, http.MethodPost, provisioningClusters, body)
	if statusOf(err) == http.StatusConflict {
		return fmt.Errorf("%w: %s", ErrClusterExists, name)
	}
	return err
}

// DeleteCluster deletes the provisioning cluster of the name.
func (c *Client) DeleteCluster(ctx context.Context, name string) error {
	_, err := c.do(ctx, http.MethodDelete, clusterPath(name), nil)
	if statusOf(err) == http.StatusNotFound {
		return nil
	}
	return err
}

// WaitClusterID waits until Rancher has made its management cluster for the provisioning cluster and returns
// its id (c-xxxxx).
func (c *Client) WaitClusterID(ctx context.Context, name string) (string, error) {
	var id string
	err := c.poll(ctx, "the Rancher id of cluster "+name, func() (bool, error) {
		cluster, found, err := c.GetCluster(ctx, name)
		if err != nil {
			return false, err
		}
		if !found {
			// Just created: Rancher makes the creator its owner a moment later; until then the cluster is not
			// visible to a standard user. Keep waiting (the poll has a timeout).
			return false, nil
		}
		id = cluster.Status.ClusterName
		return id != "", nil
	})
	return id, err
}

type registrationToken struct {
	ClusterID   string `json:"clusterId"`
	ManifestURL string `json:"manifestUrl"`
	Token       string `json:"token"`
}

// RegistrationManifest returns the manifest that registers the cluster's agent, creating a registration token
// when the cluster has none.
func (c *Client) RegistrationManifest(ctx context.Context, clusterID string) ([]byte, error) {
	manifestURL, err := c.manifestURL(ctx, clusterID)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(manifestURL)
	if err != nil || !importPath.MatchString(u.Path) {
		return nil, fmt.Errorf("the registration manifest address Rancher gave for cluster %s has an unknown form", clusterID)
	}
	// The manifest is fetched from the server the builder talks to, whatever host Rancher's server-url names:
	// the API token is never sent elsewhere.
	data, err := c.do(ctx, http.MethodGet, u.EscapedPath(), nil)
	if err != nil {
		return nil, fmt.Errorf("fetching the registration manifest of cluster %s: %w", clusterID, err)
	}
	return data, nil
}

func (c *Client) manifestURL(ctx context.Context, clusterID string) (string, error) {
	// tokens says the cluster has a registration token, maybe without its manifest address yet.
	tokens := false
	find := func() (string, error) {
		data, err := c.do(ctx, http.MethodGet, registrationTokens+"?clusterId="+url.QueryEscape(clusterID), nil)
		if statusOf(err) == http.StatusForbidden {
			return "", nil // the creator's rights on the new cluster are not there yet
		}
		if err != nil {
			return "", fmt.Errorf("listing the registration tokens of cluster %s: %w", clusterID, err)
		}
		var list struct {
			Data []registrationToken `json:"data"`
		}
		if err = json.Unmarshal(data, &list); err != nil {
			return "", fmt.Errorf("reading the registration tokens of cluster %s: %w", clusterID, err)
		}
		for _, t := range list.Data {
			c.addSecret(t.Token)
		}
		for _, t := range list.Data {
			if t.ClusterID != clusterID {
				continue
			}
			tokens = true
			if t.ManifestURL != "" {
				return t.ManifestURL, nil
			}
		}
		return "", nil
	}

	manifestURL, err := find()
	if err != nil || manifestURL != "" {
		return manifestURL, err
	}

	if !tokens {
		body := map[string]string{"type": "clusterRegistrationToken", "clusterId": clusterID}
		// 409: Rancher made the default token meanwhile; 403: the creator's rights are not there yet, and Rancher
		// makes the default token of an imported cluster itself. The poll below waits for either.
		if _, err = c.do(ctx, http.MethodPost, registrationTokens, body); err != nil && statusOf(err) != http.StatusConflict &&
			statusOf(err) != http.StatusForbidden {
			return "", fmt.Errorf("creating a registration token for cluster %s: %w", clusterID, err)
		}
	}
	err = c.poll(ctx, "the registration manifest of cluster "+clusterID, func() (bool, error) {
		manifestURL, err = find()
		return manifestURL != "", err
	})
	return manifestURL, err
}

func (c *Client) poll(ctx context.Context, what string, done func() (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, c.pollTimeout)
	defer cancel()
	for {
		ok, err := done()
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("no answer with %s from Rancher within %s", what, c.pollTimeout)
		case <-time.After(c.pollInterval):
		}
	}
}

func clusterPath(name string) string {
	return provisioningClusters + "/" + Namespace + "/" + url.PathEscape(name)
}
