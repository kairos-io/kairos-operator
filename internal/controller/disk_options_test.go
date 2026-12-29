package controller

import (
	buildv1alpha2 "github.com/kairos-io/kairos-operator/api/v1alpha2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var _ = Describe("raw disk builds with spec.artifacts.disk", func() {
	type cmdBuilder func(*buildv1alpha2.OSArtifact, string, *buildv1alpha2.ArtifactSpec) string

	builders := map[string]cmdBuilder{
		"cloud": buildCloudImageCmd,
		"azure": buildAzureCmd,
		"gce":   buildGCECmd,
	}
	allKeys := []string{diskKeyBootActive, diskKeyStateSlots, diskKeyNoRecovery}

	DescribeTable("passes the disk.* options to every raw-disk based build",
		func(disk *buildv1alpha2.DiskOptions, present, absent []string) {
			artifact := &buildv1alpha2.OSArtifact{ObjectMeta: metav1.ObjectMeta{Name: "disk"}}
			artifacts := &buildv1alpha2.ArtifactSpec{CloudImage: true, AzureImage: true, GCEImage: true, Disk: disk}

			for name, build := range builders {
				cmd := build(artifact, "amd64", artifacts)
				for _, arg := range present {
					Expect(cmd).To(ContainSubstring(arg), name)
				}
				for _, key := range absent {
					Expect(cmd).ToNot(ContainSubstring(key), name)
				}
			}
		},
		Entry("nil", nil, nil, allKeys),
		Entry("empty", &buildv1alpha2.DiskOptions{}, nil, allKeys),
		Entry("bootActive only",
			&buildv1alpha2.DiskOptions{BootActive: true},
			[]string{"--set 'disk.boot_active=true'"},
			[]string{diskKeyStateSlots, diskKeyNoRecovery}),
		Entry("bootActive with 2 slots",
			&buildv1alpha2.DiskOptions{BootActive: true, StateSlots: 2},
			[]string{"--set 'disk.boot_active=true'", "--set 'disk.state_slots=2'"},
			[]string{diskKeyNoRecovery}),
		Entry("single image without recovery",
			&buildv1alpha2.DiskOptions{BootActive: true, StateSlots: 1, NoRecovery: true},
			[]string{"--set 'disk.boot_active=true'", "--set 'disk.state_slots=1'", "--set 'disk.no_recovery=true'"},
			nil),
	)

	It("handles nil artifacts", func() {
		artifact := &buildv1alpha2.OSArtifact{ObjectMeta: metav1.ObjectMeta{Name: "disk"}}
		Expect(buildCloudImageCmd(artifact, "", nil)).ToNot(ContainSubstring(diskKeyBootActive))
	})
})
