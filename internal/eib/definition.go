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

// Package eib converts an Edge Image Builder (EIB) image definition and its image configuration directory into
// an Elemental configuration directory for 'elemental3 customize'.
//
// The types below follow the EIB image definition schema 1.0 to 1.3 (suse-edge/edge-image-builder,
// pkg/image/definition.go). They are a copy and not an import, so that this tool does not depend on EIB.
package eib

import (
	"bytes"
	"fmt"
	"slices"

	"go.yaml.in/yaml/v3"
)

// SupportedAPIVersions lists the EIB image definition schema versions the converter reads.
var SupportedAPIVersions = []string{"1.0", "1.1", "1.2", "1.3"}

type Definition struct {
	APIVersion               string                   `yaml:"apiVersion"`
	Image                    Image                    `yaml:"image"`
	OperatingSystem          OperatingSystem          `yaml:"operatingSystem"`
	EmbeddedArtifactRegistry EmbeddedArtifactRegistry `yaml:"embeddedArtifactRegistry"`
	Kubernetes               Kubernetes               `yaml:"kubernetes"`
}

type Image struct {
	ImageType       string `yaml:"imageType"`
	Arch            string `yaml:"arch"`
	BaseImage       string `yaml:"baseImage"`
	OutputImageName string `yaml:"outputImageName"`
}

type OperatingSystem struct {
	KernelArgs       []string         `yaml:"kernelArgs"`
	Groups           []Group          `yaml:"groups"`
	Users            []User           `yaml:"users"`
	Systemd          Systemd          `yaml:"systemd"`
	Suma             Suma             `yaml:"suma"`
	Packages         Packages         `yaml:"packages"`
	IsoConfiguration IsoConfiguration `yaml:"isoConfiguration"`
	RawConfiguration RawConfiguration `yaml:"rawConfiguration"`
	Time             Time             `yaml:"time"`
	Proxy            Proxy            `yaml:"proxy"`
	Keymap           string           `yaml:"keymap"`
	EnableFIPS       bool             `yaml:"enableFIPS"`
}

type IsoConfiguration struct {
	InstallDevice string `yaml:"installDevice"`
}

type RawConfiguration struct {
	DiskSize                 string `yaml:"diskSize"`
	LUKSKey                  string `yaml:"luksKey"`
	ExpandEncryptedPartition bool   `yaml:"expandEncryptedPartition"`
}

type Packages struct {
	NoGPGCheck      bool      `yaml:"noGPGCheck"`
	EnableExtras    bool      `yaml:"enableExtras"`
	PKGList         []string  `yaml:"packageList"`
	AdditionalRepos []AddRepo `yaml:"additionalRepos"`
	RegCode         string    `yaml:"sccRegistrationCode"`
}

type AddRepo struct {
	URL      string `yaml:"url"`
	Unsigned bool   `yaml:"unsigned"`
	Priority int    `yaml:"priority"`
}

type User struct {
	Username          string   `yaml:"username"`
	UID               int      `yaml:"uid"`
	EncryptedPassword string   `yaml:"encryptedPassword"`
	SSHKeys           []string `yaml:"sshKeys"`
	PrimaryGroup      string   `yaml:"primaryGroup"`
	SecondaryGroups   []string `yaml:"secondaryGroups"`
	CreateHomeDir     bool     `yaml:"createHomeDir"`
}

type Group struct {
	Name string `yaml:"name"`
	GID  int    `yaml:"gid"`
}

type Systemd struct {
	Enable  []string `yaml:"enable"`
	Disable []string `yaml:"disable"`
}

type Suma struct {
	Host          string `yaml:"host"`
	ActivationKey string `yaml:"activationKey"`
}

type Time struct {
	Timezone string `yaml:"timezone"`
	NTP      NTP    `yaml:"ntp"`
}

type NTP struct {
	ForceWait bool     `yaml:"forceWait"`
	Pools     []string `yaml:"pools"`
	Servers   []string `yaml:"servers"`
}

type Proxy struct {
	HTTPProxy  string   `yaml:"httpProxy"`
	HTTPSProxy string   `yaml:"httpsProxy"`
	NoProxy    []string `yaml:"noProxy"`
}

type EmbeddedArtifactRegistry struct {
	ContainerImages []ContainerImage `yaml:"images"`
	Registries      []Registry       `yaml:"registries"`
}

type ContainerImage struct {
	Name string `yaml:"name"`
}

type Registry struct {
	URI            string         `yaml:"uri"`
	Authentication Authentication `yaml:"authentication"`
}

type Authentication struct {
	Username string `yaml:"username"`
	Password string `yaml:"password"`
}

type Kubernetes struct {
	Version   string    `yaml:"version"`
	Network   Network   `yaml:"network"`
	Nodes     []Node    `yaml:"nodes"`
	Manifests Manifests `yaml:"manifests"`
	Helm      Helm      `yaml:"helm"`
}

type Network struct {
	APIHost string `yaml:"apiHost"`
	APIVIP4 string `yaml:"apiVIP"`
	APIVIP6 string `yaml:"apiVIP6"`
}

type Node struct {
	Hostname    string `yaml:"hostname"`
	Type        string `yaml:"type"`
	Initializer bool   `yaml:"initializer"`
}

type Manifests struct {
	URLs []string `yaml:"urls"`
}

type Helm struct {
	Charts       []HelmChart      `yaml:"charts"`
	Repositories []HelmRepository `yaml:"repositories"`
}

type HelmChart struct {
	Name                  string   `yaml:"name"`
	ReleaseName           string   `yaml:"releaseName"`
	RepositoryName        string   `yaml:"repositoryName"`
	Version               string   `yaml:"version"`
	TargetNamespace       string   `yaml:"targetNamespace"`
	CreateNamespace       bool     `yaml:"createNamespace"`
	InstallationNamespace string   `yaml:"installationNamespace"`
	ValuesFile            string   `yaml:"valuesFile"`
	APIVersions           []string `yaml:"apiVersions"`
}

type HelmRepository struct {
	Name           string         `yaml:"name"`
	URL            string         `yaml:"url"`
	Authentication Authentication `yaml:"authentication"`
	PlainHTTP      bool           `yaml:"plainHTTP"`
	SkipTLSVerify  bool           `yaml:"skipTLSVerify"`
	CAFile         string         `yaml:"caFile"`
}

// ParseDefinition reads an EIB image definition. Unlike EIB it does not refuse fields it does not know: they are
// returned by PresentFields and reported as unknown, so that one conversion lists every problem at once.
func ParseDefinition(data []byte) (*Definition, error) {
	var def Definition
	if err := yaml.Unmarshal(data, &def); err != nil {
		return nil, fmt.Errorf("parsing the EIB image definition: %w", err)
	}
	if def.APIVersion == "" {
		return nil, fmt.Errorf("the EIB image definition has no apiVersion")
	}
	if !slices.Contains(SupportedAPIVersions, def.APIVersion) {
		return nil, fmt.Errorf("EIB image definition apiVersion %q is not supported, supported: %v", def.APIVersion, SupportedAPIVersions)
	}
	return &def, nil
}

// PresentFields returns the path of every leaf field set in the definition, in document order and without
// duplicates. List items are written as "[]": operatingSystem.users[].username.
func PresentFields(data []byte) ([]string, error) {
	var root yaml.Node
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(&root); err != nil {
		return nil, fmt.Errorf("parsing the EIB image definition: %w", err)
	}
	var fields []string
	seen := map[string]bool{}
	var walk func(n *yaml.Node, path string)
	walk = func(n *yaml.Node, path string) {
		switch n.Kind {
		case yaml.DocumentNode:
			for _, c := range n.Content {
				walk(c, path)
			}
		case yaml.MappingNode:
			for i := 0; i+1 < len(n.Content); i += 2 {
				key := n.Content[i].Value
				if path != "" {
					key = path + "." + key
				}
				walk(n.Content[i+1], key)
			}
		case yaml.SequenceNode:
			scalars := true
			for _, c := range n.Content {
				if c.Kind != yaml.ScalarNode {
					scalars = false
					walk(c, path+"[]")
				}
			}
			if scalars && path != "" && !seen[path] {
				seen[path] = true
				fields = append(fields, path)
			}
		default:
			if path != "" && !seen[path] && n.Tag != "!!null" {
				seen[path] = true
				fields = append(fields, path)
			}
		}
	}
	walk(&root, "")
	return fields, nil
}
