package controller

import (
	"encoding/json"

	buildv1alpha2 "github.com/kairos-io/kairos-operator/api/v1alpha2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var _ = Describe("OSArtifact schema", func() {
	newArtifact := func(name string, opts *buildv1alpha2.BuildOptions) *buildv1alpha2.OSArtifact {
		return &buildv1alpha2.OSArtifact{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: buildv1alpha2.OSArtifactSpec{
				Image: buildv1alpha2.ImageSpec{BuildOptions: opts},
			},
		}
	}

	It("rejects buildOptions without baseImage at admission", func() {
		err := k8sClient.Create(ctx, newArtifact("no-base-image", &buildv1alpha2.BuildOptions{Version: "v3.6.0"}))
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected an invalid error, got %v", err)
		Expect(err.Error()).To(ContainSubstring("baseImage"))
	})

	It("accepts buildOptions with baseImage", func() {
		artifact := newArtifact("with-base-image", &buildv1alpha2.BuildOptions{Version: "v3.6.0", BaseImage: "ubuntu:24.04"})
		Expect(k8sClient.Create(ctx, artifact)).To(Succeed())
		Expect(k8sClient.Delete(ctx, artifact)).To(Succeed())
	})
})

var _ = Describe("OSArtifact disk options schema", func() {
	newArtifact := func(artifacts *buildv1alpha2.ArtifactSpec) *buildv1alpha2.OSArtifact {
		return &buildv1alpha2.OSArtifact{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "disk-options-", Namespace: "default"},
			Spec: buildv1alpha2.OSArtifactSpec{
				Image:     buildv1alpha2.ImageSpec{Ref: "quay.io/kairos/test:latest"},
				Artifacts: artifacts,
			},
		}
	}

	DescribeTable("admits valid disk options",
		func(artifacts *buildv1alpha2.ArtifactSpec) {
			artifact := newArtifact(artifacts)
			Expect(k8sClient.Create(ctx, artifact)).To(Succeed())
			Expect(k8sClient.Delete(ctx, artifact)).To(Succeed())
		},
		Entry("no disk", &buildv1alpha2.ArtifactSpec{CloudImage: true}),
		Entry("empty disk on an ISO", &buildv1alpha2.ArtifactSpec{ISO: true, Disk: &buildv1alpha2.DiskOptions{}}),
		Entry("bootActive on gce", &buildv1alpha2.ArtifactSpec{
			GCEImage: true, Disk: &buildv1alpha2.DiskOptions{BootActive: true}}),
		Entry("bootActive with 2 slots", &buildv1alpha2.ArtifactSpec{
			CloudImage: true, Disk: &buildv1alpha2.DiskOptions{BootActive: true, StateSlots: 2}}),
		Entry("single image without recovery", &buildv1alpha2.ArtifactSpec{
			AzureImage: true, Disk: &buildv1alpha2.DiskOptions{BootActive: true, StateSlots: 1, NoRecovery: true}}),
	)

	DescribeTable("rejects invalid disk options",
		func(artifacts *buildv1alpha2.ArtifactSpec, wantErr string) {
			err := k8sClient.Create(ctx, newArtifact(artifacts))
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected an invalid error, got %v", err)
			Expect(err.Error()).To(ContainSubstring(wantErr))
		},
		Entry("stateSlots above range", &buildv1alpha2.ArtifactSpec{
			CloudImage: true, Disk: &buildv1alpha2.DiskOptions{BootActive: true, StateSlots: 4}}, "stateSlots"),
		Entry("negative stateSlots", &buildv1alpha2.ArtifactSpec{
			CloudImage: true, Disk: &buildv1alpha2.DiskOptions{BootActive: true, StateSlots: -1}}, "stateSlots"),
		Entry("stateSlots without bootActive", &buildv1alpha2.ArtifactSpec{
			CloudImage: true, Disk: &buildv1alpha2.DiskOptions{StateSlots: 1}}, "stateSlots requires bootActive"),
		Entry("noRecovery without bootActive", &buildv1alpha2.ArtifactSpec{
			CloudImage: true, Disk: &buildv1alpha2.DiskOptions{NoRecovery: true}}, "noRecovery requires bootActive"),
		Entry("noRecovery with default slots", &buildv1alpha2.ArtifactSpec{
			CloudImage: true, Disk: &buildv1alpha2.DiskOptions{BootActive: true, NoRecovery: true}}, "upgrade transition image"),
		Entry("noRecovery with 2 slots", &buildv1alpha2.ArtifactSpec{
			CloudImage: true, Disk: &buildv1alpha2.DiskOptions{BootActive: true, StateSlots: 2, NoRecovery: true}}, "upgrade transition image"),
		Entry("bootActive on an ISO only", &buildv1alpha2.ArtifactSpec{
			ISO: true, Disk: &buildv1alpha2.DiskOptions{BootActive: true}}, "requires at least one of cloudImage"),
	)
})

var _ = Describe("BuildOptions JSON", func() {
	// Objects admitted before baseImage became required have no baseImage.
	// Updates such as finalizer removal must not add `baseImage: ""`, or
	// minLength rejects them and the object is stuck in Terminating.
	It("omits an empty baseImage when serialized", func() {
		data, err := json.Marshal(buildv1alpha2.BuildOptions{Version: "v3.6.0"})
		Expect(err).NotTo(HaveOccurred())
		Expect(string(data)).NotTo(ContainSubstring("baseImage"))
	})
})
