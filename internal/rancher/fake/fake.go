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

// Package fake is a fake Rancher server for tests: the few API calls of the image tool's Rancher client, with
// authentication, provisioning clusters, registration tokens, import manifests and failures on demand.
package fake

import (
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
)

// Server answers the few Rancher API calls of the client, with the API token, provisioning clusters,
// registration tokens and import manifests of a real server, and failures on demand.
type Server struct {
	mu sync.Mutex

	server *httptest.Server

	apiToken string
	regToken string

	// clusters by name
	clusters map[string]*Cluster
	requests []string

	// AutoToken says Rancher makes a new cluster's default registration token by itself.
	AutoToken bool
	// IDAfter is the number of GETs of a new cluster before it shows its Rancher id; -1 never.
	IDAfter int
	// TokenAfter is the number of GETs of the token list before the manifest URL shows.
	TokenAfter int

	// ServerErrors makes the next N API requests answer 503.
	ServerErrors int
	// ImportStatus makes the import manifest answer this status.
	ImportStatus int
	// ImportBody replaces the import manifest.
	ImportBody string
	// CreateStatus makes the create of a cluster answer this status.
	CreateStatus int
	// DeleteStatus makes the delete of a cluster answer this status.
	DeleteStatus int
	// RedirectTo makes every API request answer a redirect to this server.
	RedirectTo string
	// StandardUser answers as Rancher does for a user without rights in fleet-default (L65, real Rancher v2.15):
	// a GET by name of a cluster the user does not own, or of none, is 403 Forbidden, and the list shows only the
	// user's own clusters. A cluster the user creates is its own after OwnerAfter more requests for it.
	StandardUser bool
	// OwnerAfter is the number of requests for a new cluster (GET by name) answered 403 before its creator owns it.
	OwnerAfter int

	// CreateBodies are the bodies of the cluster creates received.
	CreateBodies []map[string]any
	// Deleted are the names of the clusters deleted.
	Deleted []string
	// TokenCreations counts the registration tokens created.
	TokenCreations int
}

// Cluster is a provisioning cluster of the fake server.
type Cluster struct {
	// ID is Rancher's id of the cluster.
	ID string
	// RKEConfig says Rancher provisions the cluster.
	RKEConfig bool
	// Ready says the cluster's agent is connected.
	Ready bool
	// Tokens says the cluster has a registration token.
	Tokens bool
	// Owned says the user of the API token owns the cluster (with StandardUser).
	Owned bool

	ownerWait int
	gets      int
	tokenGets int
}

const typeKey = "type"

// APIToken is the only API token the fake server accepts; RegistrationToken is the registration token of every
// cluster. Both look like real ones so that a leak is easy to find.
const (
	APIToken          = "token-x7k2p:9s8d7f6g5h4j3k2l1zxcvbnmqwertyuiopasdfghjkl" //nolint:gosec // test value
	RegistrationToken = "regtok4p9x2m7q5w8e3r6t1y0uzxcvbnmasdfghjklqwertyuiop"    //nolint:gosec // test value
)

// New starts a fake Rancher server with TLS.
func New() *Server {
	f := &Server{
		apiToken: APIToken,
		regToken: RegistrationToken,
		clusters: map[string]*Cluster{},
	}
	f.server = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	return f
}

// Close stops the server.
func (f *Server) Close() { f.server.Close() }

// URL is the address of the server.
func (f *Server) URL() string { return f.server.URL }

// CAPEM is the certificate of the server, PEM encoded.
func (f *Server) CAPEM() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.server.Certificate().Raw})
}

// AddCluster adds an existing cluster.
func (f *Server) AddCluster(name string, c *Cluster) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clusters[name] = c
}

// Count counts the requests received whose "METHOD path" starts with prefix.
func (f *Server) Count(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.requests {
		if strings.HasPrefix(r, prefix) {
			n++
		}
	}
	return n
}

// Manifest is the registration manifest the server gives.
func (f *Server) Manifest() string {
	secret := base64.StdEncoding.EncodeToString([]byte(f.regToken))
	server := base64.StdEncoding.EncodeToString([]byte(f.server.URL))
	return `---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: proxy-clusterrole-kubeapiserver
rules:
- apiGroups: [""]
  resources: [nodes/metrics, nodes/proxy, nodes/stats, nodes/log, nodes/spec]
  verbs: [get, list, watch, create]
---
apiVersion: v1
kind: Namespace
metadata:
  name: cattle-system
---
apiVersion: v1
kind: Secret
metadata:
  name: cattle-credentials-1a2b3c4
  namespace: cattle-system
type: Opaque
data:
  url: "` + server + `"
  token: "` + secret + `"
  namespace: ""
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: cattle-cluster-agent
  namespace: cattle-system
spec:
  selector:
    matchLabels:
      app: cattle-cluster-agent
  template:
    metadata:
      labels:
        app: cattle-cluster-agent
    spec:
      serviceAccountName: cattle
      containers:
      - name: cluster-register
        image: rancher/rancher-agent:v2.15.3
        env:
        - name: CATTLE_SERVER
          value: "` + f.server.URL + `"
        - name: CATTLE_CA_CHECKSUM
          value: "0123456789abcdef"
`
}

func (f *Server) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	path := r.URL.Path
	f.requests = append(f.requests, r.Method+" "+path)

	if strings.HasPrefix(path, "/v3/import/") {
		// Rancher serves the import manifest without authentication: the token in the path is the secret.
		if path != fmt.Sprintf("/v3/import/%s_%s.yaml", f.regToken, "c-m-abcde") {
			http.NotFound(w, r)
			return
		}
		if f.ImportStatus != 0 {
			w.WriteHeader(f.ImportStatus)
			_, _ = io.WriteString(w, `{"type":"error","message":"import failed"}`)
			return
		}
		if f.ImportBody != "" {
			_, _ = io.WriteString(w, f.ImportBody)
			return
		}
		_, _ = io.WriteString(w, f.Manifest())
		return
	}

	if r.Header.Get("Authorization") != "Bearer "+f.apiToken {
		writeError(w, http.StatusUnauthorized, "Unauthorized", "must authenticate")
		return
	}
	if f.RedirectTo != "" {
		http.Redirect(w, r, f.RedirectTo+path, http.StatusFound) //nolint:gosec // the redirect is the test
		return
	}
	if f.ServerErrors > 0 {
		f.ServerErrors--
		writeError(w, http.StatusServiceUnavailable, "ServiceUnavailable", "busy")
		return
	}

	const clusters = "/v1/provisioning.cattle.io.clusters"
	switch {
	case r.Method == http.MethodPost && path == clusters:
		f.create(w, r)
	case r.Method == http.MethodGet && path == clusters+"/fleet-default":
		f.listClusters(w)
	case strings.HasPrefix(path, clusters+"/fleet-default/"):
		f.byName(w, r, strings.TrimPrefix(path, clusters+"/fleet-default/"))
	case path == "/v3/clusterregistrationtokens" && r.Method == http.MethodGet:
		f.listTokens(w, r.URL.Query().Get("clusterId"))
	case path == "/v3/clusterregistrationtokens" && r.Method == http.MethodPost:
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.TokenCreations++
		for _, c := range f.clusters {
			if c.ID == body["clusterId"] {
				c.Tokens = true
			}
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"type":"clusterRegistrationToken","manifestUrl":""}`)
	default:
		writeError(w, http.StatusNotFound, "NotFound", "no such path")
	}
}

// byName answers a GET or DELETE of one provisioning cluster.
func (f *Server) byName(w http.ResponseWriter, r *http.Request, name string) {
	c, ok := f.clusters[name]
	if f.StandardUser && (!ok || !f.owns(c)) {
		writeError(w, http.StatusForbidden, "Forbidden", "clusters.provisioning.cattle.io \""+name+"\" is forbidden: User \"u-test\" cannot get resource \"clusters\" in API group \"provisioning.cattle.io\" in the namespace \"fleet-default\"")
		return
	}
	if !ok {
		writeError(w, http.StatusNotFound, "NotFound", "clusters.provisioning.cattle.io \""+name+"\" not found")
		return
	}
	if r.Method == http.MethodDelete {
		if f.DeleteStatus != 0 {
			writeError(w, f.DeleteStatus, "Forbidden", "no")
			return
		}
		delete(f.clusters, name)
		f.Deleted = append(f.Deleted, name)
		w.WriteHeader(http.StatusOK)
		return
	}
	c.gets++
	f.writeCluster(w, name, c)
}

func (f *Server) create(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "BadRequest", "bad json")
		return
	}
	f.CreateBodies = append(f.CreateBodies, body)
	if f.CreateStatus != 0 {
		writeError(w, f.CreateStatus, "AlreadyExists", "clusters.provisioning.cattle.io already exists")
		return
	}
	meta, _ := body["metadata"].(map[string]any)
	name, _ := meta["name"].(string)
	if _, ok := f.clusters[name]; ok {
		writeError(w, http.StatusConflict, "AlreadyExists", "clusters.provisioning.cattle.io \""+name+"\" already exists")
		return
	}
	f.clusters[name] = &Cluster{ID: "c-m-abcde", Tokens: f.AutoToken, Owned: true, ownerWait: f.OwnerAfter}
	w.WriteHeader(http.StatusCreated)
	f.writeCluster(w, name, f.clusters[name])
}

// owns says the user owns c now; a new cluster becomes the creator's after OwnerAfter requests.
func (f *Server) owns(c *Cluster) bool {
	if !c.Owned {
		return false
	}
	if c.ownerWait > 0 {
		c.ownerWait--
		return false
	}
	return true
}

// listClusters lists the clusters the user may see: all, or with StandardUser its own ones.
func (f *Server) listClusters(w http.ResponseWriter) {
	data := []map[string]any{}
	for name, c := range f.clusters {
		if f.StandardUser && (!c.Owned || c.ownerWait > 0) {
			continue
		}
		data = append(data, clusterObject(name, c, f.IDAfter))
	}
	_ = json.NewEncoder(w).Encode(map[string]any{typeKey: "collection", "data": data})
}

func clusterObject(name string, c *Cluster, idAfter int) map[string]any {
	status := map[string]any{"ready": c.Ready}
	if c.ID != "" && idAfter >= 0 && c.gets > idAfter {
		status["clusterName"] = c.ID
	}
	spec := map[string]any{}
	if c.RKEConfig {
		spec["rkeConfig"] = map[string]any{"machinePools": []any{}}
	}
	return map[string]any{
		typeKey:    "provisioning.cattle.io.cluster",
		"metadata": map[string]any{"name": name, "namespace": "fleet-default"},
		"spec":     spec,
		"status":   status,
	}
}

func (f *Server) writeCluster(w http.ResponseWriter, name string, c *Cluster) {
	_ = json.NewEncoder(w).Encode(clusterObject(name, c, f.IDAfter))
}

func (f *Server) listTokens(w http.ResponseWriter, clusterID string) {
	data := []map[string]any{}
	for _, c := range f.clusters {
		if c.ID != clusterID || !c.Tokens {
			continue
		}
		c.tokenGets++
		manifestURL := ""
		if c.tokenGets > f.TokenAfter {
			// Rancher names its own server-url here, which may differ from the address the builder uses.
			manifestURL = fmt.Sprintf("https://rancher.internal.example/v3/import/%s_%s.yaml", f.regToken, c.ID)
		}
		data = append(data, map[string]any{
			"id": c.ID + ":default-token", "clusterId": c.ID, "token": f.regToken, "manifestUrl": manifestURL,
			"insecureCommand": "curl --insecure -sfL " + manifestURL + " | kubectl apply -f -",
		})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{typeKey: "collection", "data": data})
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{typeKey: "error", "status": fmt.Sprint(status), "code": code, "message": message})
}
