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

package rancher

import (
	"errors"
	"fmt"
	"strings"

	imgrancher "github.com/suse/elemental/v3/internal/image/rancher"
)

// Token returns the builder's Rancher API token from the environment: the variable TokenEnv, or the file that
// TokenFileEnv names. Exactly one of them must be set. The token is never read from the configuration directory.
func Token(getenv func(string) string, readFile func(string) ([]byte, error)) (string, error) {
	token := strings.TrimSpace(getenv(imgrancher.TokenEnv))
	file := strings.TrimSpace(getenv(imgrancher.TokenFileEnv))
	switch {
	case token != "" && file != "":
		return "", fmt.Errorf("both %s and %s are set; set one", imgrancher.TokenEnv, imgrancher.TokenFileEnv)
	case token != "":
		return token, nil
	case file != "":
		data, err := readFile(file)
		if err != nil {
			// The path is not secret; the error of the read does not hold the content.
			return "", fmt.Errorf("reading the Rancher API token from %s (%s): %w", file, imgrancher.TokenFileEnv, err)
		}
		if token = strings.TrimSpace(string(data)); token == "" {
			return "", fmt.Errorf("the file %s (%s) is empty", file, imgrancher.TokenFileEnv)
		}
		return token, nil
	}
	return "", errors.New("kubernetes/rancher.yaml asks to register the cluster in Rancher, but no Rancher API token is given: set " +
		imgrancher.TokenEnv + " or " + imgrancher.TokenFileEnv + " (or give a fetched registrationManifest instead of url)")
}
