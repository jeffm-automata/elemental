/*
Copyright © 2025-2026 SUSE LLC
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

package v0

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/go-playground/validator/v10"

	"github.com/suse/elemental/v3/internal/image"
	"github.com/suse/elemental/v3/internal/image/install"
	"github.com/suse/elemental/v3/internal/image/kubernetes"
	"github.com/suse/elemental/v3/internal/image/release"
	"github.com/suse/elemental/v3/pkg/deployment"
)

const (
	elementalLifecycleManager = "elemental-lifecycle-manager"
	helmReleaseNameMaxLen     = 53
)

// helmReleaseNameRegex matches the release names accepted by Helm
var helmReleaseNameRegex = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)

var (
	validate *validator.Validate
	once     sync.Once
)

func getValidator() *validator.Validate {
	once.Do(func() {
		validate = validator.New(validator.WithRequiredStructEnabled())
		_ = validate.RegisterValidation("disksize", validateDiskSize)
		_ = validate.RegisterValidation("netbooturl", validateNetbootURL)
		_ = validate.RegisterValidation("lcmrequired", validateLifecycleManager)
		_ = validate.RegisterValidation("helmreleasename", validateHelmReleaseName)
		// install.yaml holds types of the deployment package (rwVolumes), whose tags are its own
		if err := deployment.RegisterValidations(validate); err != nil {
			panic(err)
		}
	})
	return validate
}

func validateNetbootURL(fl validator.FieldLevel) bool {
	u, err := url.Parse(fl.Field().String())
	if err != nil || u.Host == "" {
		return false
	}

	switch strings.ToLower(u.Scheme) {
	case "http", "https", "nfs":
		return true
	default:
		return false
	}
}

// validateHelmReleaseName validates the field holding the release name a Helm chart is
// deployed with: releaseName when set, the chart name otherwise.
func validateHelmReleaseName(fl validator.FieldLevel) bool {
	// The chart name is only used as release name when releaseName is not set
	if fl.StructFieldName() == "Name" {
		releaseName, _, _, ok := fl.GetStructFieldOKAdvanced2(fl.Parent(), "ReleaseName")
		if ok && releaseName.String() != "" {
			return true
		}
	}

	name := fl.Field().String()
	return len(name) <= helmReleaseNameMaxLen && helmReleaseNameRegex.MatchString(name)
}

func validateDiskSize(fl validator.FieldLevel) bool {
	diskSize, ok := fl.Field().Interface().(install.DiskSize)
	if !ok {
		return false
	}
	if diskSize == "" {
		return true
	}
	return diskSize.IsValid()
}

// validateLifecycleManager is meant to be set on the Release field. It ensures the Elemental
// lifecycle manager chart is listed in the release components whenever Kubernetes is enabled
// in the parent configuration.
func validateLifecycleManager(fl validator.FieldLevel) bool {
	conf, ok := fl.Parent().Interface().(image.Configuration)
	if !ok {
		return false
	}

	if !conf.IsKubernetesEnabled() {
		return true
	}

	return slices.ContainsFunc(conf.Release.Components.HelmCharts, func(c release.HelmChart) bool {
		return c.Name == elementalLifecycleManager
	})
}

// validateExternalBootstrap rejects the cluster.yaml settings that describe one particular cluster
// when the image is built for clusters that are formed at boot.
func validateExternalBootstrap(k *kubernetes.Kubernetes) error {
	if !k.ExternalBootstrap {
		return nil
	}

	var messages []string
	if len(k.Nodes) > 0 {
		messages = append(messages, "field \"nodes\" must not be set")
	}

	if k.Network != (kubernetes.Network{}) {
		messages = append(messages, "field \"network\" must not be set")
	}

	if len(messages) > 0 {
		return fmt.Errorf("validation failed: externalBootstrap is enabled in cluster.yaml: %s", strings.Join(messages, "; "))
	}

	return nil
}

// validatePreloadImages rejects preloaded images where there is no build-time installation to
// fill the image store in, or nothing to fill it with.
func validatePreloadImages(conf *image.Configuration) error {
	preload := conf.Installation.RAW.PreloadImages
	if preload == nil {
		return nil
	}

	if !conf.Installation.RAW.Preinstalled {
		return fmt.Errorf("validation failed: field \"raw.preloadImages\" in install.yaml requires \"raw.preinstalled: true\"")
	}

	if !preload.IncludeRelease() && len(preload.Images) == 0 {
		return fmt.Errorf("validation failed: field \"raw.preloadImages\" in install.yaml lists no images and excludes those of the release")
	}

	return nil
}

func Validate(conf *image.Configuration) error {
	err := getValidator().Struct(conf)
	if err == nil {
		if err = validateExternalBootstrap(&conf.Kubernetes); err != nil {
			return err
		}
		return validatePreloadImages(conf)
	}

	var validationErrors validator.ValidationErrors
	if errors.As(err, &validationErrors) {
		var messages []string
		for _, vErr := range validationErrors {
			switch vErr.Tag() {
			case "required":
				messages = append(messages, fmt.Sprintf("field %q is required", vErr.Namespace()))
			case "oneof":
				messages = append(messages, fmt.Sprintf("field %q must be one of [%s], but got %q", vErr.Namespace(), vErr.Param(), vErr.Value()))
			case "disksize":
				messages = append(messages, fmt.Sprintf("field %q must be a valid disk size (e.g., 10G, 500M), but got %q", vErr.Namespace(), vErr.Value()))
			case "url":
				messages = append(messages, fmt.Sprintf("field %q must be a valid URL, but got %q", vErr.Namespace(), vErr.Value()))
			case "netbooturl":
				messages = append(messages, fmt.Sprintf("field %q must be an http, https, or nfs URL, but got %q", vErr.Namespace(), vErr.Value()))
			case "hostname":
				messages = append(messages, fmt.Sprintf("field %q must be a valid hostname, but got %q", vErr.Namespace(), vErr.Value()))
			case "helmreleasename":
				switch vErr.StructField() {
				case "Name":
					messages = append(messages, fmt.Sprintf("field %q with value %q is invalid as a Helm release name (at most %d lowercase letters, digits, '-' or '.'), set releaseName instead", vErr.Namespace(), vErr.Value(), helmReleaseNameMaxLen))
				default: // ReleaseName
					messages = append(messages, fmt.Sprintf("field %q must be a valid Helm release name of at most %d lowercase letters, digits, '-' or '.', but got %q", vErr.Namespace(), helmReleaseNameMaxLen, vErr.Value()))
				}
			case "lcmrequired":
				messages = append(messages, fmt.Sprintf("chart %q must be listed under components.helm in release.yaml when Kubernetes is enabled", elementalLifecycleManager))
			default:
				messages = append(messages, fmt.Sprintf("field %q failed validation on tag %q", vErr.Namespace(), vErr.Tag()))
			}
		}
		return fmt.Errorf("validation failed: %s", strings.Join(messages, "; "))
	}

	return err
}
