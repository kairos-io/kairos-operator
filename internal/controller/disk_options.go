/*
Copyright 2026.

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

package controller

import (
	"fmt"
	"strings"

	buildv1alpha2 "github.com/kairos-io/kairos-operator/api/v1alpha2"
)

// auroraboot keys for spec.artifacts.disk, validated by the CRD schema.
const (
	diskKeyBootActive = "disk.boot_active"
	diskKeyStateSlots = "disk.state_slots"
	diskKeyNoRecovery = "disk.no_recovery"
)

// writeDiskArgs appends the auroraboot --set flags for spec.artifacts.disk.
func writeDiskArgs(c *strings.Builder, artifacts *buildv1alpha2.ArtifactSpec) {
	if artifacts == nil || artifacts.Disk == nil {
		return
	}
	disk := artifacts.Disk
	if disk.BootActive {
		fmt.Fprintf(c, " --set '%s=true'", diskKeyBootActive)
	}
	if disk.StateSlots != 0 {
		fmt.Fprintf(c, " --set '%s=%d'", diskKeyStateSlots, disk.StateSlots)
	}
	if disk.NoRecovery {
		fmt.Fprintf(c, " --set '%s=true'", diskKeyNoRecovery)
	}
}
