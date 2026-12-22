/*
Copyright © 2022-2026 SUSE LLC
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

package migrate

import "syscall"

// Umask is the file mode creation mask the migrate commands run with. What they write into the state directory,
// the overlay and the new system (and what the prepare hook and the installation's programs write) then gets the
// same modes whoever calls them: a caller's umask of 027 (sudo) would otherwise make the new system's unit and
// configuration files 640 and its directories 750.
const Umask = 0o022

// SetUmask sets Umask for the whole process and returns the mask it had.
func SetUmask() int {
	return syscall.Umask(Umask)
}
