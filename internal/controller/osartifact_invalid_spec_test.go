package controller

import (
	"context"

	buildv1alpha2 "github.com/kairos-io/kairos-operator/api/v1alpha2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var _ = Describe("OSArtifact rejected by spec validation", func() {
	var artifact *buildv1alpha2.OSArtifact

	newReconciler := func(objs ...client.Object) *OSArtifactReconciler {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
		cl := fake.NewClientBuilder().
			WithScheme(scheme.Scheme).
			WithObjects(append([]client.Object{ns}, objs...)...).
			WithStatusSubresource(&buildv1alpha2.OSArtifact{}).
			Build()
		return &OSArtifactReconciler{Client: cl, Scheme: scheme.Scheme}
	}

	latest := func(r *OSArtifactReconciler) *buildv1alpha2.OSArtifact {
		got := &buildv1alpha2.OSArtifact{}
		Expect(r.Get(context.Background(), client.ObjectKeyFromObject(artifact), got)).To(Succeed())
		return got
	}

	builderPods := func(r *OSArtifactReconciler) []corev1.Pod {
		var pods corev1.PodList
		Expect(r.List(context.Background(), &pods, client.MatchingLabels{artifactLabel: artifact.Name})).To(Succeed())
		return pods.Items
	}

	pvcs := func(r *OSArtifactReconciler) []corev1.PersistentVolumeClaim {
		var list corev1.PersistentVolumeClaimList
		Expect(r.List(context.Background(), &list, client.MatchingLabels{artifactLabel: artifact.Name})).To(Succeed())
		return list.Items
	}

	reconcile := func(r *OSArtifactReconciler) (ctrl.Result, error) {
		return r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(artifact)})
	}

	BeforeEach(func() {
		artifact = &buildv1alpha2.OSArtifact{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "my-artifact",
				Namespace:  "default",
				UID:        types.UID("22222222-2222-2222-2222-222222222222"),
				Finalizers: []string{FinalizerName},
			},
			Spec: buildv1alpha2.OSArtifactSpec{
				Image:     buildv1alpha2.ImageSpec{Ref: "quay.io/kairos/opensuse:leap-15.6-core-amd64-generic-v3.6.0"},
				Artifacts: &buildv1alpha2.ArtifactSpec{ISO: true},
			},
		}
	})

	When("the spec is invalid", func() {
		BeforeEach(func() {
			artifact.Spec.Artifacts.OverlayISOVolume = "nonexistent-volume"
		})

		It("sets phase Error with the reason, returns no error and creates nothing", func() {
			r := newReconciler(artifact)

			result, err := r.startBuild(context.Background(), artifact)
			Expect(err).ToNot(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))

			got := latest(r)
			Expect(got.Status.Phase).To(BeEquivalentTo(buildv1alpha2.Error))
			Expect(got.Status.Message).To(HavePrefix("invalid OSArtifact spec: "))
			Expect(got.Status.Message).To(ContainSubstring("overlayISOVolume"))
			Expect(builderPods(r)).To(BeEmpty())
			Expect(pvcs(r)).To(BeEmpty())
		})

		It("does not write the status again when nothing changed", func() {
			r := newReconciler(artifact)

			_, err := reconcile(r)
			Expect(err).ToNot(HaveOccurred())
			first := latest(r)
			Expect(first.Status.Phase).To(BeEquivalentTo(buildv1alpha2.Error))

			_, err = reconcile(r)
			Expect(err).ToNot(HaveOccurred())
			Expect(latest(r).ResourceVersion).To(Equal(first.ResourceVersion))
			Expect(builderPods(r)).To(BeEmpty())
		})

		It("starts the build once the spec is fixed", func() {
			r := newReconciler(artifact)

			_, err := reconcile(r)
			Expect(err).ToNot(HaveOccurred())
			Expect(latest(r).Status.Phase).To(BeEquivalentTo(buildv1alpha2.Error))

			fixed := latest(r)
			fixed.Spec.Artifacts.OverlayISOVolume = ""
			Expect(r.Update(context.Background(), fixed)).To(Succeed())

			_, err = reconcile(r)
			Expect(err).ToNot(HaveOccurred())
			got := latest(r)
			Expect(got.Status.Phase).To(BeEquivalentTo(buildv1alpha2.Building))
			Expect(got.Status.Message).To(BeEmpty())
			Expect(builderPods(r)).To(HaveLen(1))
		})
	})

	It("starts a build for a valid spec", func() {
		r := newReconciler(artifact)

		result, err := r.startBuild(context.Background(), artifact)
		Expect(err).ToNot(HaveOccurred())
		Expect(result).To(Equal(ctrl.Result{}))

		got := latest(r)
		Expect(got.Status.Phase).To(BeEquivalentTo(buildv1alpha2.Building))
		Expect(got.Status.Message).To(BeEmpty())
		Expect(builderPods(r)).To(HaveLen(1))
	})

	It("does not rebuild an artifact in phase Error for another reason", func() {
		artifact.Status = buildv1alpha2.OSArtifactStatus{
			Phase:   buildv1alpha2.Error,
			Message: "builder pod my-artifact failed",
		}
		r := newReconciler(artifact)

		_, err := reconcile(r)
		Expect(err).ToNot(HaveOccurred())
		Expect(latest(r).Status.Phase).To(BeEquivalentTo(buildv1alpha2.Error))
		Expect(builderPods(r)).To(BeEmpty())
	})
})
