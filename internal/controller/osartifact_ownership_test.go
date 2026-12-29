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
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var _ = Describe("OSArtifact ConfigMap and PVC ownership", func() {
	var artifact *buildv1alpha2.OSArtifact

	newReconciler := func(objs ...client.Object) *OSArtifactReconciler {
		cl := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(objs...).Build()
		return &OSArtifactReconciler{Client: cl, Scheme: scheme.Scheme}
	}

	ownerRefTo := func(a *buildv1alpha2.OSArtifact) []metav1.OwnerReference {
		return []metav1.OwnerReference{{
			APIVersion: buildv1alpha2.GroupVersion.String(),
			Kind:       "OSArtifact",
			Name:       a.Name,
			UID:        a.UID,
		}}
	}

	BeforeEach(func() {
		artifact = &buildv1alpha2.OSArtifact{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-artifact",
				Namespace: "default",
				UID:       types.UID("11111111-1111-1111-1111-111111111111"),
			},
			Spec: buildv1alpha2.OSArtifactSpec{
				Artifacts: &buildv1alpha2.ArtifactSpec{OSRelease: "ID=kairos"},
			},
		}
	})

	Describe("CreateConfigMap", func() {
		It("refuses a ConfigMap with the same name that has no owner", func() {
			foreign := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: artifact.Name, Namespace: artifact.Namespace},
				Data:       map[string]string{"app.conf": "user data"},
			}
			r := newReconciler(foreign)

			err := r.CreateConfigMap(context.Background(), artifact)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("already exists and is not owned by this OSArtifact"))

			got := &corev1.ConfigMap{}
			Expect(r.Get(context.Background(), client.ObjectKeyFromObject(foreign), got)).To(Succeed())
			Expect(got.Data).To(Equal(map[string]string{"app.conf": "user data"}))
		})

		It("refuses a ConfigMap owned by another OSArtifact", func() {
			other := artifact.DeepCopy()
			other.Name = "other-artifact"
			other.UID = types.UID("22222222-2222-2222-2222-222222222222")
			foreign := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:            artifact.Name,
					Namespace:       artifact.Namespace,
					OwnerReferences: ownerRefTo(other),
				},
			}
			r := newReconciler(foreign)

			err := r.CreateConfigMap(context.Background(), artifact)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("already exists and is not owned by this OSArtifact"))
		})

		It("accepts a ConfigMap this OSArtifact already owns", func() {
			r := newReconciler()
			Expect(r.CreateConfigMap(context.Background(), artifact)).To(Succeed())
			Expect(r.CreateConfigMap(context.Background(), artifact)).To(Succeed())
		})
	})

	Describe("createPVC", func() {
		It("refuses a PVC with the same name that has no owner", func() {
			foreign := &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Name: artifact.Name + "-artifacts", Namespace: artifact.Namespace},
			}
			r := newReconciler(foreign)

			_, err := r.createPVC(context.Background(), artifact)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("already exists and is not owned by this OSArtifact"))
		})

		It("refuses a PVC owned by another OSArtifact", func() {
			other := artifact.DeepCopy()
			other.Name = "other-artifact"
			other.UID = types.UID("22222222-2222-2222-2222-222222222222")
			foreign := &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:            artifact.Name + "-artifacts",
					Namespace:       artifact.Namespace,
					OwnerReferences: ownerRefTo(other),
				},
			}
			r := newReconciler(foreign)

			_, err := r.createPVC(context.Background(), artifact)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("already exists and is not owned by this OSArtifact"))
		})

		It("returns the existing PVC this OSArtifact already owns", func() {
			r := newReconciler()
			first, err := r.createPVC(context.Background(), artifact)
			Expect(err).ToNot(HaveOccurred())

			second, err := r.createPVC(context.Background(), artifact)
			Expect(err).ToNot(HaveOccurred())
			Expect(second.Name).To(Equal(first.Name))
		})
	})
})

var _ = Describe("OSArtifact ownership refusal in status", func() {
	var artifact *buildv1alpha2.OSArtifact

	newReconciler := func(objs ...client.Object) *OSArtifactReconciler {
		cl := fake.NewClientBuilder().
			WithScheme(scheme.Scheme).
			WithObjects(objs...).
			WithStatusSubresource(&buildv1alpha2.OSArtifact{}).
			Build()
		return &OSArtifactReconciler{Client: cl, Scheme: scheme.Scheme}
	}

	statusMessage := func(r *OSArtifactReconciler) string {
		got := &buildv1alpha2.OSArtifact{}
		Expect(r.Get(context.Background(), client.ObjectKeyFromObject(artifact), got)).To(Succeed())
		return got.Status.Message
	}

	BeforeEach(func() {
		artifact = &buildv1alpha2.OSArtifact{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-artifact",
				Namespace: "default",
				UID:       types.UID("11111111-1111-1111-1111-111111111111"),
			},
			Spec: buildv1alpha2.OSArtifactSpec{
				Image:     buildv1alpha2.ImageSpec{Ref: "quay.io/kairos/opensuse:leap-15.6-core-amd64-generic-v3.6.0"},
				Artifacts: &buildv1alpha2.ArtifactSpec{ISO: true},
			},
		}
	})

	It("records a foreign ConfigMap in status.message", func() {
		foreign := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: artifact.Name, Namespace: artifact.Namespace},
		}
		r := newReconciler(artifact, foreign)

		_, err := r.startBuild(context.Background(), artifact)
		Expect(err).To(HaveOccurred())
		Expect(statusMessage(r)).To(Equal(err.Error()))
		Expect(statusMessage(r)).To(ContainSubstring(`configmap "my-artifact" already exists and is not owned by this OSArtifact`))
	})

	It("records a foreign PVC in status.message", func() {
		foreign := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: artifact.Name + "-artifacts", Namespace: artifact.Namespace},
		}
		r := newReconciler(artifact, foreign)

		_, err := r.startBuild(context.Background(), artifact)
		Expect(err).To(HaveOccurred())
		Expect(statusMessage(r)).To(ContainSubstring(`persistentvolumeclaim "my-artifact-artifacts" already exists and is not owned by this OSArtifact`))
	})

	It("records a foreign rendered OCI spec Secret in status.message", func() {
		artifact.Spec.Image = buildv1alpha2.ImageSpec{
			BuildOptions: &buildv1alpha2.BuildOptions{Version: "v3.6.0", BaseImage: "ubuntu:22.04"},
		}
		foreign := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: artifact.Name + "-rendered-ocispec", Namespace: artifact.Namespace},
		}
		r := newReconciler(artifact, foreign)

		_, err := r.startBuild(context.Background(), artifact)
		Expect(err).To(HaveOccurred())
		Expect(statusMessage(r)).To(ContainSubstring(`secret "my-artifact-rendered-ocispec" already exists and is not owned by this OSArtifact`))
	})

	It("leaves status.message empty for other errors", func() {
		artifact.Spec.Image = buildv1alpha2.ImageSpec{
			OCISpec: &buildv1alpha2.OCISpec{Ref: &buildv1alpha2.SecretKeySelector{Name: "missing-ocispec"}},
		}
		r := newReconciler(artifact)

		_, err := r.startBuild(context.Background(), artifact)
		Expect(err).To(HaveOccurred())
		Expect(statusMessage(r)).To(BeEmpty())
	})

	It("clears the message once the build starts", func() {
		foreign := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: artifact.Name, Namespace: artifact.Namespace},
		}
		r := newReconciler(artifact, foreign)

		_, err := r.startBuild(context.Background(), artifact)
		Expect(err).To(HaveOccurred())
		Expect(statusMessage(r)).ToNot(BeEmpty())

		Expect(r.Delete(context.Background(), foreign)).To(Succeed())
		_, err = r.startBuild(context.Background(), artifact)
		Expect(err).ToNot(HaveOccurred())

		got := &buildv1alpha2.OSArtifact{}
		Expect(r.Get(context.Background(), client.ObjectKeyFromObject(artifact), got)).To(Succeed())
		Expect(got.Status.Phase).To(BeEquivalentTo(buildv1alpha2.Building))
		Expect(got.Status.Message).To(BeEmpty())
	})
})
