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

package rancher_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	imgrancher "github.com/suse/elemental/v3/internal/image/rancher"
	"github.com/suse/elemental/v3/internal/rancher"
	"github.com/suse/elemental/v3/internal/rancher/fake"
)

var _ = Describe("Rancher client", Label("rancher"), func() {
	var srv *fake.Server
	var logs *strings.Builder
	var logf func(string, ...any)

	fast := rancher.WithTiming(5*time.Second, 3, 10*time.Millisecond, 10*time.Millisecond, 2*time.Second)

	newClient := func(opts ...rancher.Option) *rancher.Client {
		c, err := rancher.New(srv.URL(), fake.APIToken, append([]rancher.Option{rancher.WithCACert(srv.CAPEM()), fast}, opts...)...)
		Expect(err).NotTo(HaveOccurred())
		return c
	}

	// noSecrets checks that neither the builder's API token nor the cluster's registration token is in s.
	noSecrets := func(s string) {
		GinkgoHelper()
		Expect(s).NotTo(ContainSubstring(fake.APIToken))
		Expect(s).NotTo(ContainSubstring("9s8d7f6g5h4j3k2l1"))
		Expect(s).NotTo(ContainSubstring(fake.RegistrationToken))
	}

	BeforeEach(func() {
		srv = fake.New()
		logs = &strings.Builder{}
		logf = func(format string, a ...any) { fmt.Fprintf(logs, format+"\n", a...) }
	})

	AfterEach(func() {
		srv.Close()
	})

	It("Creates an imported cluster and fetches its registration manifest", func() {
		reg, err := newClient().Register(context.Background(), rancher.Request{
			ClusterName: "edge-0042", Description: "store 42", Labels: map[string]string{"site": "store-42"},
		}, logf)
		Expect(err).NotTo(HaveOccurred())
		Expect(reg.Created).To(BeTrue())
		Expect(reg.ClusterID).To(Equal("c-m-abcde"))
		Expect(rancher.CheckManifest(reg.Manifest)).To(Succeed())
		Expect(string(reg.Manifest)).To(ContainSubstring("cattle-cluster-agent"))

		Expect(srv.CreateBodies).To(HaveLen(1))
		body := srv.CreateBodies[0]
		Expect(body["type"]).To(Equal("provisioning.cattle.io.cluster"))
		Expect(body["spec"]).To(Equal(map[string]any{}))
		Expect(body["metadata"]).To(HaveKeyWithValue("name", "edge-0042"))
		Expect(body["metadata"]).To(HaveKeyWithValue("namespace", "fleet-default"))
		Expect(body["metadata"]).To(HaveKeyWithValue("labels", map[string]any{"site": "store-42"}))
		Expect(body["metadata"]).To(HaveKeyWithValue("annotations", map[string]any{"field.cattle.io/description": "store 42"}))

		// No default token: the client made one and waited for its manifest address.
		Expect(srv.TokenCreations).To(Equal(1))
		// The manifest came from the server the client talks to, not from Rancher's server-url host.
		Expect(srv.Count("GET /v3/import/")).To(Equal(1))

		Expect(logs.String()).To(ContainSubstring("Creating the imported cluster edge-0042 in Rancher at " + srv.URL()))
		Expect(logs.String()).To(ContainSubstring("the node will connect to " + strings.TrimPrefix(srv.URL(), "https://")))
		noSecrets(logs.String())
	})

	It("Uses the default registration token Rancher made", func() {
		srv.AutoToken = true
		srv.IDAfter = 2
		srv.TokenAfter = 1
		reg, err := newClient().Register(context.Background(), rancher.Request{ClusterName: "c1"}, logf)
		Expect(err).NotTo(HaveOccurred())
		Expect(reg.ClusterID).To(Equal("c-m-abcde"))
		Expect(srv.TokenCreations).To(Equal(0))
	})

	It("Stops when the cluster name exists in Rancher", func() {
		srv.AddCluster("c1", &fake.Cluster{ID: "c-m-abcde", Tokens: true})
		_, err := newClient().Register(context.Background(), rancher.Request{ClusterName: "c1"}, logf)
		Expect(err).To(MatchError(ContainSubstring("a cluster named c1 exists in Rancher")))
		Expect(err.Error()).To(ContainSubstring("reuseExisting: true"))
		Expect(srv.CreateBodies).To(BeEmpty())
		Expect(srv.Deleted).To(BeEmpty())
	})

	It("Reuses an existing imported cluster that is not connected when asked to", func() {
		srv.AddCluster("c1", &fake.Cluster{ID: "c-m-abcde", Tokens: true})
		reg, err := newClient().Register(context.Background(), rancher.Request{ClusterName: "c1", ReuseExisting: true}, logf)
		Expect(err).NotTo(HaveOccurred())
		Expect(reg.Created).To(BeFalse())
		Expect(srv.CreateBodies).To(BeEmpty())
		Expect(logs.String()).To(ContainSubstring("Using the existing imported cluster c1"))
	})

	It("Never reuses a cluster Rancher provisions or one that is connected", func() {
		srv.AddCluster("prov", &fake.Cluster{ID: "c-m-abcde", RKEConfig: true, Tokens: true})
		_, err := newClient().Register(context.Background(), rancher.Request{ClusterName: "prov", ReuseExisting: true}, logf)
		Expect(err).To(MatchError(ContainSubstring("provisioned by Rancher, not imported")))

		srv.AddCluster("live", &fake.Cluster{ID: "c-m-abcde", Ready: true, Tokens: true})
		_, err = newClient().Register(context.Background(), rancher.Request{ClusterName: "live", ReuseExisting: true}, logf)
		Expect(err).To(MatchError(ContainSubstring("is connected already")))
		Expect(errors.Is(err, rancher.ErrClusterExists) || strings.Contains(err.Error(), "exists in Rancher")).To(BeTrue())
	})

	It("Reports a name taken between the look-up and the create", func() {
		srv.CreateStatus = http.StatusConflict
		_, err := newClient().Register(context.Background(), rancher.Request{ClusterName: "c1"}, logf)
		Expect(err).To(MatchError(ContainSubstring("cluster exists in Rancher: c1")))
		Expect(srv.Deleted).To(BeEmpty())
	})

	It("Creates the cluster with the rights of a standard user, who may not read fleet-default", func() {
		// Real Rancher (L65): GET of a cluster the user does not own, or of none, is 403; the creator owns the new
		// cluster a moment after the create.
		srv.StandardUser = true
		srv.OwnerAfter = 2
		reg, err := newClient().Register(context.Background(), rancher.Request{ClusterName: "c1"}, logf)
		Expect(err).NotTo(HaveOccurred())
		Expect(reg.Created).To(BeTrue())
		Expect(reg.ClusterID).To(Equal("c-m-abcde"))
		Expect(srv.CreateBodies).To(HaveLen(1))
		Expect(srv.Count("GET /v1/provisioning.cattle.io.clusters/fleet-default/c1")).To(BeNumerically(">=", 4), "403 twice, then owned")
		Expect(srv.Count("GET /v1/provisioning.cattle.io.clusters/fleet-default")).To(BeNumerically(">", srv.Count("GET /v1/provisioning.cattle.io.clusters/fleet-default/")))
		Expect(srv.Deleted).To(BeEmpty())
		noSecrets(logs.String())
	})

	It("Stops, as a standard user, for a name another user's cluster holds", func() {
		srv.StandardUser = true
		srv.AddCluster("c1", &fake.Cluster{ID: "c-m-other", Tokens: true})
		_, err := newClient().Register(context.Background(), rancher.Request{ClusterName: "c1"}, logf)
		Expect(err).To(MatchError(ContainSubstring("cluster exists in Rancher: c1")))
		Expect(srv.CreateBodies).To(HaveLen(1), "not visible, so the create is tried and refused")
		Expect(srv.Deleted).To(BeEmpty())
	})

	It("Says that Rancher does not answer, without a secret, after its retries", func() {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		Expect(err).NotTo(HaveOccurred())
		addr := l.Addr().String()
		Expect(l.Close()).To(Succeed())

		c, err := rancher.New("https://"+addr, fake.APIToken, fast)
		Expect(err).NotTo(HaveOccurred())
		_, err = c.Register(context.Background(), rancher.Request{ClusterName: "c1"}, logf)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("Rancher at " + addr + " does not answer"))
		noSecrets(err.Error())
	})

	It("Retries answers 5xx", func() {
		srv.ServerErrors = 2
		_, err := newClient().Register(context.Background(), rancher.Request{ClusterName: "c1"}, logf)
		Expect(err).NotTo(HaveOccurred())
	})

	It("Explains a refused or insufficient API token", func() {
		c, err := rancher.New(srv.URL(), "token-wrong:nope", rancher.WithCACert(srv.CAPEM()), fast)
		Expect(err).NotTo(HaveOccurred())
		_, err = c.Register(context.Background(), rancher.Request{ClusterName: "c1"}, logf)
		Expect(err).To(MatchError(ContainSubstring("HTTP 401")))
		Expect(err.Error()).To(ContainSubstring("the API token was refused"))
		Expect(err.Error()).NotTo(ContainSubstring("token-wrong:nope"))

		srv.CreateStatus = http.StatusForbidden
		_, err = newClient().Register(context.Background(), rancher.Request{ClusterName: "c1"}, logf)
		Expect(err).To(MatchError(ContainSubstring("HTTP 403")))
		Expect(err.Error()).To(ContainSubstring("lacks a right"))
	})

	It("Deletes the cluster it created when the manifest can not be fetched, and redacts the import path", func() {
		srv.ImportStatus = http.StatusInternalServerError
		_, err := newClient().Register(context.Background(), rancher.Request{ClusterName: "c1"}, logf)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("/v3/import/<redacted>"))
		Expect(err.Error()).To(ContainSubstring("cluster c1 was deleted again from Rancher"))
		Expect(srv.Deleted).To(ConsistOf("c1"))
		noSecrets(err.Error())
		noSecrets(logs.String())
	})

	It("Says so when the delete after a failure fails too", func() {
		srv.ImportStatus = http.StatusInternalServerError
		srv.DeleteStatus = http.StatusForbidden
		_, err := newClient().Register(context.Background(), rancher.Request{ClusterName: "c1"}, logf)
		Expect(err).To(MatchError(ContainSubstring("deleting cluster c1 again from Rancher failed too, delete it in Rancher")))
	})

	It("Refuses an answer that is no registration manifest, and deletes the cluster", func() {
		srv.ImportBody = "<html><body>Rancher login</body></html>"
		_, err := newClient().Register(context.Background(), rancher.Request{ClusterName: "c1"}, logf)
		Expect(err).To(MatchError(ContainSubstring("not a Rancher registration manifest")))
		Expect(err.Error()).NotTo(ContainSubstring("login"))
		Expect(srv.Deleted).To(ConsistOf("c1"))
	})

	It("Gives up when Rancher does not give the cluster an id, and deletes the cluster", func() {
		srv.IDAfter = -1
		c := newClient(rancher.WithTiming(5*time.Second, 1, time.Millisecond, 10*time.Millisecond, 100*time.Millisecond))
		_, err := c.Register(context.Background(), rancher.Request{ClusterName: "c1"}, logf)
		Expect(err).To(MatchError(ContainSubstring("no answer with the Rancher id of cluster c1 from Rancher")))
		Expect(srv.Deleted).To(ConsistOf("c1"))
	})

	It("Does not follow a redirect with the token", func() {
		other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			Fail("the redirect was followed")
		}))
		defer other.Close()
		srv.RedirectTo = other.URL
		_, err := newClient().Register(context.Background(), rancher.Request{ClusterName: "c1"}, logf)
		Expect(err).To(MatchError(ContainSubstring("HTTP 302")))
	})

	It("Does not trust an unknown certificate authority", func() {
		c, err := rancher.New(srv.URL(), fake.APIToken, fast)
		Expect(err).NotTo(HaveOccurred())
		_, err = c.Register(context.Background(), rancher.Request{ClusterName: "c1"}, logf)
		Expect(err).To(MatchError(ContainSubstring("certificate")))
		noSecrets(err.Error())

		c, err = rancher.New(srv.URL(), fake.APIToken, rancher.WithInsecureSkipTLSVerify(), fast)
		Expect(err).NotTo(HaveOccurred())
		_, err = c.Register(context.Background(), rancher.Request{ClusterName: "c1"}, logf)
		Expect(err).NotTo(HaveOccurred())
	})

	It("Refuses bad client settings", func() {
		_, err := rancher.New("http://r.example.com", fake.APIToken)
		Expect(err).To(MatchError(ContainSubstring("https")))
		_, err = rancher.New("https://r.example.com", " ")
		Expect(err).To(MatchError(ContainSubstring("empty")))
		_, err = rancher.New("https://r.example.com", "a b")
		Expect(err).To(MatchError(ContainSubstring("white space")))
		_, err = rancher.New("https://r.example.com", fake.APIToken, rancher.WithCACert([]byte("no pem")))
		Expect(err).To(MatchError(ContainSubstring("no PEM certificate")))
	})

	It("Undoes a created cluster on request only", func() {
		c := newClient()
		reg, err := c.Register(context.Background(), rancher.Request{ClusterName: "c1"}, logf)
		Expect(err).NotTo(HaveOccurred())

		cause := errors.New("image build failed")
		Expect(c.Undo(context.Background(), &rancher.Registration{}, "c1", cause)).To(Equal(cause))
		Expect(srv.Deleted).To(BeEmpty())

		err = c.Undo(context.Background(), reg, "c1", cause)
		Expect(err).To(MatchError(ContainSubstring("image build failed; cluster c1 was deleted again from Rancher")))
		Expect(srv.Deleted).To(ConsistOf("c1"))
	})
})

var _ = Describe("Registration manifest", Label("rancher"), func() {
	It("Accepts a Rancher manifest and names its server", func() {
		f := fake.New()
		defer f.Close()
		data := []byte(f.Manifest())
		Expect(rancher.CheckManifest(data)).To(Succeed())
		Expect(rancher.ManifestServer(data)).To(Equal(strings.TrimPrefix(f.URL(), "https://")))
	})

	DescribeTable("Refuses what is not one, without quoting it",
		func(data string) {
			err := rancher.CheckManifest([]byte(data))
			Expect(err).To(MatchError(ContainSubstring("not a Rancher registration manifest")))
			Expect(err.Error()).NotTo(ContainSubstring("s3cr3t"))
		},
		Entry("empty", ""),
		Entry("not YAML", "{{ s3cr3t"),
		Entry("no agent", "apiVersion: v1\nkind: Secret\nmetadata: {name: x, namespace: cattle-system}\ndata: {token: s3cr3t}\n"),
		Entry("no secret", "apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: cattle-cluster-agent, namespace: cattle-system}\n"),
	)
})

var _ = Describe("API token", Label("rancher"), func() {
	env := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}

	It("Reads the token from the environment or from a file", func() {
		token, err := rancher.Token(env(map[string]string{imgrancher.TokenEnv: " " + fake.APIToken + "\n"}), os.ReadFile)
		Expect(err).NotTo(HaveOccurred())
		Expect(token).To(Equal(fake.APIToken))

		file := filepath.Join(GinkgoT().TempDir(), "token")
		Expect(os.WriteFile(file, []byte(fake.APIToken+"\n"), 0o600)).To(Succeed())
		token, err = rancher.Token(env(map[string]string{imgrancher.TokenFileEnv: file}), os.ReadFile)
		Expect(err).NotTo(HaveOccurred())
		Expect(token).To(Equal(fake.APIToken))
	})

	It("Fails clearly without a token, with two, or with an empty file", func() {
		_, err := rancher.Token(env(nil), os.ReadFile)
		Expect(err).To(MatchError(ContainSubstring("set ELEMENTAL_RANCHER_TOKEN or ELEMENTAL_RANCHER_TOKEN_FILE")))

		_, err = rancher.Token(env(map[string]string{imgrancher.TokenEnv: fake.APIToken, imgrancher.TokenFileEnv: "/x"}), os.ReadFile)
		Expect(err).To(MatchError(ContainSubstring("both")))
		Expect(err.Error()).NotTo(ContainSubstring(fake.APIToken))

		file := filepath.Join(GinkgoT().TempDir(), "token")
		Expect(os.WriteFile(file, []byte("\n"), 0o600)).To(Succeed())
		_, err = rancher.Token(env(map[string]string{imgrancher.TokenFileEnv: file}), os.ReadFile)
		Expect(err).To(MatchError(ContainSubstring("is empty")))
	})
})
