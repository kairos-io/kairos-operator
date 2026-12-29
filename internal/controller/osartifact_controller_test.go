package controller

import (
	"context"
	"fmt"
	"os"
	"time"

	buildv1alpha2 "github.com/kairos-io/kairos-operator/api/v1alpha2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	testImageName         = "quay.io/kairos/opensuse:leap-15.6-core-amd64-generic-v3.6.0"
	ukiKeysVolumeName     = "uki-keys" // volume name used in UKI tests
	buildahCertsMountPath = "/etc/ssl/buildah/certs"
	buildContextMountPath = "/workspace"
	caCertsVolumeName     = "my-ca-certs"
)

var _ = Describe("OSArtifactReconciler", func() {
	var r *OSArtifactReconciler
	var artifact *buildv1alpha2.OSArtifact
	var namespace string
	var restConfig *rest.Config
	var clientset *kubernetes.Clientset
	var err error

	// boolPtr returns a pointer to the given bool value
	boolPtr := func(v bool) *bool {
		return &v
	}

	// findContainerByName finds a container by name in a pod's containers
	findContainerByName := func(pod *corev1.Pod, name string) *corev1.Container {
		for i := range pod.Spec.Containers {
			if pod.Spec.Containers[i].Name == name {
				return &pod.Spec.Containers[i]
			}
		}
		return nil
	}

	// findInitContainerByName finds an init container by name in a pod
	findInitContainerByName := func(pod *corev1.Pod, name string) *corev1.Container {
		for i := range pod.Spec.InitContainers {
			if pod.Spec.InitContainers[i].Name == name {
				return &pod.Spec.InitContainers[i]
			}
		}
		return nil
	}

	// findContainerInPod finds a container by name in init or main containers (e.g. buildah-build can be either when OCI-only).
	findContainerInPod := func(pod *corev1.Pod, name string) *corev1.Container {
		if c := findInitContainerByName(pod, name); c != nil {
			return c
		}
		return findContainerByName(pod, name)
	}

	// testContainerCommand tests that a container exists with expected command substrings
	testContainerCommand := func(containerName string, expectedSubstrings []string) {
		pvc, err := r.createPVC(context.TODO(), artifact)
		Expect(err).ToNot(HaveOccurred())

		pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
		Expect(err).ToNot(HaveOccurred())

		container := findContainerByName(pod, containerName)
		Expect(container).ToNot(BeNil())
		Expect(container.Args).To(HaveLen(1))
		for _, substr := range expectedSubstrings {
			Expect(container.Args[0]).To(ContainSubstring(substr))
		}
	}

	// testCloudConfigInclusion tests that cloud-config flag is included in container args
	testCloudConfigInclusion := func(containerName string) {
		secretName := artifact.Name + "-cloudconfig"
		_, err := clientset.CoreV1().Secrets(namespace).Create(context.TODO(),
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      secretName,
					Namespace: namespace,
				},
				StringData: map[string]string{
					"cloud-config.yaml": "#cloud-config\nusers:\n  - name: test",
				},
				Type: "Opaque",
			}, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())

		if artifact.Spec.Artifacts == nil {
			artifact.Spec.Artifacts = &buildv1alpha2.ArtifactSpec{}
		}
		artifact.Spec.Artifacts.CloudConfigRef = &buildv1alpha2.SecretKeySelector{Name: secretName, Key: "cloud-config.yaml"}
		testContainerCommand(containerName, []string{"--cloud-config /cloud-config.yaml"})
	}

	BeforeEach(func() {
		// These tests require a real cluster (USE_EXISTING_CLUSTER=true). Use `make controller-tests`
		// which sets up Kind and installs CRDs but does not deploy the operator. The test uses a
		// direct client and is the only actor creating resources (e.g. the rendered OCI spec Secret).
		if os.Getenv("USE_EXISTING_CLUSTER") != "true" {
			Skip("OSArtifact tests require USE_EXISTING_CLUSTER=true - skipping in envtest environment")
		}

		restConfig = ctrl.GetConfigOrDie()
		clientset, err = kubernetes.NewForConfig(restConfig)
		Expect(err).ToNot(HaveOccurred())
		namespace = createRandomNamespace(clientset)

		artifact = &buildv1alpha2.OSArtifact{
			TypeMeta: metav1.TypeMeta{
				Kind:       "OSArtifact",
				APIVersion: buildv1alpha2.GroupVersion.String(),
			},
			ObjectMeta: metav1.ObjectMeta{
				Namespace: namespace,
				Name:      randStringRunes(10),
			},
			Spec: buildv1alpha2.OSArtifactSpec{
				Image:     buildv1alpha2.ImageSpec{Ref: testImageName},
				Artifacts: &buildv1alpha2.ArtifactSpec{}, // Ref requires artifacts (validation)
			},
		}

		scheme := runtime.NewScheme()
		utilruntime.Must(clientgoscheme.AddToScheme(scheme))
		utilruntime.Must(buildv1alpha2.AddToScheme(scheme))

		r = &OSArtifactReconciler{
			ToolImage:    fmt.Sprintf("quay.io/kairos/auroraboot:%s", CompatibleAurorabootVersion),
			BuildahImage: fmt.Sprintf("quay.io/buildah/stable:%s", CompatibleBuildahVersion),
		}

		// Create a direct client (no cache) for tests - we don't need reconciliation
		// This avoids the complexity of managing a running manager
		directClient, err := client.New(restConfig, client.Options{Scheme: scheme})
		Expect(err).ToNot(HaveOccurred())
		r.Client = directClient
		r.Scheme = scheme
	})

	JustBeforeEach(func() {
		k8s := dynamic.NewForConfigOrDie(restConfig)
		artifacts := k8s.Resource(
			schema.GroupVersionResource{
				Group:    buildv1alpha2.GroupVersion.Group,
				Version:  buildv1alpha2.GroupVersion.Version,
				Resource: "osartifacts",
			},
		).Namespace(namespace)

		uArtifact := unstructured.Unstructured{}
		uArtifact.Object, _ = runtime.DefaultUnstructuredConverter.ToUnstructured(artifact)
		resp, err := artifacts.Create(context.TODO(), &uArtifact, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		// Update the local object with the one fetched from k8s
		err = runtime.DefaultUnstructuredConverter.FromUnstructured(resp.Object, artifact)
		Expect(err).ToNot(HaveOccurred())
	})

	AfterEach(func() {
		deleteNamespace(clientset, namespace)
	})

	Describe("CreateConfigMap", func() {
		It("creates a ConfigMap with no error", func() {
			ctx := context.Background()
			err := r.CreateConfigMap(ctx, artifact)
			Expect(err).ToNot(HaveOccurred())
			c, err := clientset.CoreV1().ConfigMaps(namespace).Get(context.TODO(), artifact.Name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(c).ToNot(BeNil())
		})
	})

	Describe("CreateBuilderPod", func() {
		When("image.ociSpec is set", func() {
			BeforeEach(func() {
				secretName := artifact.Name + "-ocispec"

				_, err := clientset.CoreV1().Secrets(namespace).Create(context.TODO(),
					&corev1.Secret{
						ObjectMeta: metav1.ObjectMeta{
							Name:      secretName,
							Namespace: namespace,
						},
						StringData: map[string]string{
							OCISpecSecretKey: "FROM ubuntu",
						},
						Type: "Opaque",
					}, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())

				artifact.Spec.Image = buildv1alpha2.ImageSpec{
					OCISpec: &buildv1alpha2.OCISpec{
						Ref: &buildv1alpha2.SecretKeySelector{Name: secretName, Key: OCISpecSecretKey},
					},
				}
			})

			It("creates a container to build the image", func() {
				pvc, err := r.createPVC(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())

				pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
				Expect(err).ToNot(HaveOccurred())

				By("checking if a build container (buildah-build) was created")
				buildah := findContainerInPod(pod, "buildah-build")
				Expect(buildah).ToNot(BeNil())

				By("checking if the build completes successfully")
				buildahIsInit := findInitContainerByName(pod, "buildah-build") != nil
				Eventually(func() bool {
					p, err := clientset.CoreV1().Pods(namespace).Get(context.TODO(), pod.Name, metav1.GetOptions{})
					Expect(err).ToNot(HaveOccurred())
					if buildahIsInit {
						allReady := len(p.Status.InitContainerStatuses) > 0
						for _, c := range p.Status.InitContainerStatuses {
							allReady = allReady && c.Ready
						}
						return allReady
					}
					return p.Status.Phase == corev1.PodSucceeded
				}, 2*time.Minute, 5*time.Second).Should(BeTrue())
			})
		})
	})

	Describe("Importers and User Volumes", func() {
		BeforeEach(func() {
			artifact.Spec.Image = buildv1alpha2.ImageSpec{Ref: testImageName}
			// Ref requires artifacts (validation); use minimal so create-image is the main container.
			artifact.Spec.Artifacts = &buildv1alpha2.ArtifactSpec{ISO: true}
		})

		When("spec.importers is set", func() {
			BeforeEach(func() {
				artifact.Spec.Volumes = []corev1.Volume{
					{
						Name:         "my-overlay",
						VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
					},
				}
				artifact.Spec.Importers = []corev1.Container{
					{
						Name:    "fetch-files",
						Image:   "curlimages/curl:latest",
						Command: []string{"/bin/sh", "-c"},
						Args:    []string{"curl -L https://example.com/files.tar.gz | tar xz -C /my-overlay"},
						VolumeMounts: []corev1.VolumeMount{
							{Name: "my-overlay", MountPath: "/my-overlay"},
						},
					},
					{
						Name:    "process-files",
						Image:   "busybox",
						Command: []string{"/bin/sh", "-c"},
						Args:    []string{"echo done"},
					},
				}
			})

			It("prepends importers before build init containers", func() {
				pvc, err := r.createPVC(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())

				pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
				Expect(err).ToNot(HaveOccurred())

				Expect(len(pod.Spec.InitContainers)).To(BeNumerically(">=", 3))
				Expect(pod.Spec.InitContainers[0].Name).To(Equal("fetch-files"))
				Expect(pod.Spec.InitContainers[1].Name).To(Equal("process-files"))
				// The build init container (image unpack) comes after importers
				Expect(pod.Spec.InitContainers[2].Name).To(HavePrefix("pull-image-"))
			})

			It("adds user volumes to the pod spec", func() {
				pvc, err := r.createPVC(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())

				pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
				Expect(err).ToNot(HaveOccurred())

				volumeNames := make([]string, 0, len(pod.Spec.Volumes))
				for _, v := range pod.Spec.Volumes {
					volumeNames = append(volumeNames, v.Name)
				}
				Expect(volumeNames).To(ContainElement("my-overlay"))
				Expect(volumeNames).To(ContainElement("artifacts"))
				Expect(volumeNames).To(ContainElement("rootfs"))
			})
		})

		When("spec.importers is empty", func() {
			It("init containers are unchanged", func() {
				pvc, err := r.createPVC(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())

				pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
				Expect(err).ToNot(HaveOccurred())

				Expect(pod.Spec.InitContainers[0].Name).To(HavePrefix("pull-image-"))
			})
		})

		When("spec.volumes is set without importers", func() {
			BeforeEach(func() {
				artifact.Spec.Volumes = []corev1.Volume{
					{
						Name:         "extra-data",
						VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
					},
				}
			})

			It("still adds user volumes to the pod spec", func() {
				pvc, err := r.createPVC(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())

				pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
				Expect(err).ToNot(HaveOccurred())

				volumeNames := make([]string, 0, len(pod.Spec.Volumes))
				for _, v := range pod.Spec.Volumes {
					volumeNames = append(volumeNames, v.Name)
				}
				Expect(volumeNames).To(ContainElement("extra-data"))
			})
		})
	})

	Describe("Volume Bindings", func() {
		BeforeEach(func() {
			artifact.Spec.Image = buildv1alpha2.ImageSpec{Ref: testImageName}
		})

		Describe("artifacts.volume binding (spec.artifacts.volume)", func() {
			BeforeEach(func() {
				artifact.Spec.Artifacts = &buildv1alpha2.ArtifactSpec{ISO: true, Volume: "my-artifacts"}
				artifact.Spec.Volumes = []corev1.Volume{
					{Name: "my-artifacts", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				}
			})

			When("artifacts.volume is set", func() {
				It("does not require a PVC and builder pod uses artifacts volume from spec.volumes", func() {
					// When artifacts.volume is set, caller passes nil for pvc; operator must not create PVC and must use the named volume as "artifacts".
					pod, err := r.createBuilderPod(context.TODO(), artifact, nil)
					Expect(err).ToNot(HaveOccurred())

					var artifactsVol *corev1.Volume
					for i := range pod.Spec.Volumes {
						if pod.Spec.Volumes[i].Name == artifactsVolumeName {
							artifactsVol = &pod.Spec.Volumes[i]
							break
						}
					}
					Expect(artifactsVol).ToNot(BeNil(), "pod should have a volume named %q", artifactsVolumeName)
					Expect(artifactsVol.EmptyDir).ToNot(BeNil(), "artifacts volume should be the user's EmptyDir (my-artifacts)")
				})

				It("mounts artifacts at /artifacts in builder containers", func() {
					pod, err := r.createBuilderPod(context.TODO(), artifact, nil)
					Expect(err).ToNot(HaveOccurred())

					// At least one container should mount "artifacts" at /artifacts (e.g. pull-image-baseimage or build-iso).
					var hasArtifactsMount bool
					for _, c := range append(pod.Spec.InitContainers, pod.Spec.Containers...) {
						for _, vm := range c.VolumeMounts {
							if vm.Name == artifactsVolumeName && vm.MountPath == "/artifacts" {
								hasArtifactsMount = true
								break
							}
						}
					}
					Expect(hasArtifactsMount).To(BeTrue(), "at least one container should mount 'artifacts' at /artifacts")
				})
			})
		})

		Describe("artifacts.volume empty (default: operator-created PVC)", func() {
			It("builder pod uses PVC for artifacts volume when artifacts.volume is not set", func() {
				Expect(artifact.Spec.Artifacts).ToNot(BeNil())
				Expect(artifact.Spec.Artifacts.Volume).To(BeEmpty())
				pvc, err := r.createPVC(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())

				pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
				Expect(err).ToNot(HaveOccurred())

				var artifactsVol *corev1.Volume
				for i := range pod.Spec.Volumes {
					if pod.Spec.Volumes[i].Name == artifactsVolumeName {
						artifactsVol = &pod.Spec.Volumes[i]
						break
					}
				}
				Expect(artifactsVol).ToNot(BeNil())
				Expect(artifactsVol.PersistentVolumeClaim).ToNot(BeNil())
				Expect(artifactsVol.PersistentVolumeClaim.ClaimName).To(Equal(pvc.Name))
			})
		})

		Describe("buildContext binding (image.ociSpec.buildContextVolume)", func() {
			BeforeEach(func() {
				secretName := artifact.Name + "-ocispec"

				_, err := clientset.CoreV1().Secrets(namespace).Create(context.TODO(),
					&corev1.Secret{
						ObjectMeta: metav1.ObjectMeta{
							Name:      secretName,
							Namespace: namespace,
						},
						StringData: map[string]string{
							OCISpecSecretKey: "FROM ubuntu",
						},
						Type: "Opaque",
					}, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())

				artifact.Spec.Image = buildv1alpha2.ImageSpec{
					OCISpec: &buildv1alpha2.OCISpec{
						Ref:                &buildv1alpha2.SecretKeySelector{Name: secretName, Key: OCISpecSecretKey},
						BuildContextVolume: "my-context",
					},
				}
				artifact.Spec.Volumes = []corev1.Volume{
					{Name: "my-context", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				}
			})

			When("buildContextVolume is set", func() {
				BeforeEach(func() {})

				It("mounts the build context volume at /workspace on buildah-build", func() {
					pvc, err := r.createPVC(context.TODO(), artifact)
					Expect(err).ToNot(HaveOccurred())

					pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
					Expect(err).ToNot(HaveOccurred())

					buildah := findContainerInPod(pod, "buildah-build")
					Expect(buildah).ToNot(BeNil())

					var hasContextMount bool
					for _, vm := range buildah.VolumeMounts {
						if vm.Name == "my-context" && vm.MountPath == buildContextMountPath {
							hasContextMount = true
						}
					}
					Expect(hasContextMount).To(BeTrue(), "buildah-build should have my-context mounted at /workspace")
				})

				It("preserves the ocispec mount at /ocispec", func() {
					pvc, err := r.createPVC(context.TODO(), artifact)
					Expect(err).ToNot(HaveOccurred())

					pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
					Expect(err).ToNot(HaveOccurred())

					buildah := findContainerInPod(pod, "buildah-build")
					Expect(buildah).ToNot(BeNil())

					var hasOCISpecMount bool
					for _, vm := range buildah.VolumeMounts {
						if vm.Name == "ocispec" && vm.MountPath == "/ocispec" {
							hasOCISpecMount = true
						}
					}
					Expect(hasOCISpecMount).To(BeTrue(), "buildah-build should still have ocispec mounted at /ocispec")
				})
			})

			When("buildContextVolume is not set", func() {
				BeforeEach(func() {
					// Parent BeforeEach already created the secret and set OCISpec with BuildContextVolume.
					// Clear BuildContextVolume and Volumes so buildah-build has no extra workspace mount.
					artifact.Spec.Image.OCISpec.BuildContextVolume = ""
					artifact.Spec.Volumes = nil
				})
				It("buildah-build does not have an extra workspace mount", func() {
					pvc, err := r.createPVC(context.TODO(), artifact)
					Expect(err).ToNot(HaveOccurred())

					pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
					Expect(err).ToNot(HaveOccurred())

					buildah := findContainerInPod(pod, "buildah-build")
					Expect(buildah).ToNot(BeNil())

					// buildah-build always has ocispec and artifacts. No extra workspace mount.
					mountNames := make([]string, 0, len(buildah.VolumeMounts))
					for _, vm := range buildah.VolumeMounts {
						mountNames = append(mountNames, vm.Name)
					}
					Expect(mountNames).To(ConsistOf("ocispec", "artifacts"))
				})
			})
		})

		Describe("image.buildEnv (OCI build container env)", func() {
			BeforeEach(func() {
				secretName := artifact.Name + "-ocispec"
				_, err := clientset.CoreV1().Secrets(namespace).Create(context.TODO(),
					&corev1.Secret{
						ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: namespace},
						StringData: map[string]string{OCISpecSecretKey: "FROM ubuntu"},
						Type:       corev1.SecretTypeOpaque,
					}, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())

				artifact.Spec.Image = buildv1alpha2.ImageSpec{
					OCISpec: &buildv1alpha2.OCISpec{
						Ref: &buildv1alpha2.SecretKeySelector{Name: secretName, Key: OCISpecSecretKey},
					},
					BuildEnv: []corev1.EnvVar{
						{Name: "HTTP_PROXY", Value: "http://proxy.example.com:3128"},
						{Name: "HTTPS_PROXY", Value: "http://proxy.example.com:3128"},
						{Name: "NO_PROXY", Value: "localhost,127.0.0.1,.cluster.local,quay.io"},
					},
				}
			})

			It("sets buildEnv on the buildah-build container", func() {
				pvc, err := r.createPVC(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())

				pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
				Expect(err).ToNot(HaveOccurred())

				buildah := findContainerInPod(pod, "buildah-build")
				Expect(buildah).ToNot(BeNil())

				envNames := make(map[string]string)
				for _, e := range buildah.Env {
					envNames[e.Name] = e.Value
				}
				Expect(envNames).To(HaveKeyWithValue("HTTP_PROXY", "http://proxy.example.com:3128"))
				Expect(envNames).To(HaveKeyWithValue("HTTPS_PROXY", "http://proxy.example.com:3128"))
				Expect(envNames).To(HaveKeyWithValue("NO_PROXY", "localhost,127.0.0.1,.cluster.local,quay.io"))
			})
		})

		Describe("image.caCertificatesVolume (OCI build container CA certs)", func() {
			BeforeEach(func() {
				secretName := artifact.Name + "-ocispec"
				_, err := clientset.CoreV1().Secrets(namespace).Create(context.TODO(),
					&corev1.Secret{
						ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: namespace},
						StringData: map[string]string{OCISpecSecretKey: "FROM ubuntu"},
						Type:       corev1.SecretTypeOpaque,
					}, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())

				_, err = clientset.CoreV1().Secrets(namespace).Create(context.TODO(),
					&corev1.Secret{
						ObjectMeta: metav1.ObjectMeta{Name: "custom-ca", Namespace: namespace},
						Data:       map[string][]byte{"ca.crt": []byte("-----BEGIN CERTIFICATE-----\nplaceholder\n-----END CERTIFICATE-----\n")},
						Type:       corev1.SecretTypeOpaque,
					}, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())

				artifact.Spec.Image = buildv1alpha2.ImageSpec{
					OCISpec: &buildv1alpha2.OCISpec{
						Ref: &buildv1alpha2.SecretKeySelector{Name: secretName, Key: OCISpecSecretKey},
					},
					CACertificatesVolume: caCertsVolumeName,
				}
				artifact.Spec.Volumes = []corev1.Volume{
					{Name: caCertsVolumeName, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "custom-ca"}}},
				}
			})

			It("mounts caCertificatesVolume at /etc/ssl/buildah/certs on the buildah-build container", func() {
				pvc, err := r.createPVC(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())

				pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
				Expect(err).ToNot(HaveOccurred())

				buildah := findContainerInPod(pod, "buildah-build")
				Expect(buildah).ToNot(BeNil())

				var hasCACertsMount bool
				for _, vm := range buildah.VolumeMounts {
					if vm.Name == caCertsVolumeName && vm.MountPath == buildahCertsMountPath && vm.ReadOnly {
						hasCACertsMount = true
						break
					}
				}
				Expect(hasCACertsMount).To(BeTrue(), "buildah-build should have my-ca-certs mounted at /etc/ssl/buildah/certs read-only")
			})
		})

		Describe("overlay bindings on build-iso (artifacts.overlayISOVolume / overlayRootfsVolume)", func() {
			BeforeEach(func() {
				artifact.Spec.Artifacts = &buildv1alpha2.ArtifactSpec{ISO: true}
			})

			When("overlayISOVolume is set", func() {
				BeforeEach(func() {
					artifact.Spec.Volumes = []corev1.Volume{
						{Name: "my-iso-overlay", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
					}
					artifact.Spec.Artifacts.OverlayISOVolume = "my-iso-overlay"
				})

				It("adds --overlay-iso flag and volume mount to build-iso", func() {
					pvc, err := r.createPVC(context.TODO(), artifact)
					Expect(err).ToNot(HaveOccurred())

					pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
					Expect(err).ToNot(HaveOccurred())

					buildIso := findContainerInPod(pod, "build-iso")
					Expect(buildIso).ToNot(BeNil())
					Expect(buildIso.Args[0]).To(ContainSubstring("--overlay-iso /overlay-iso"))

					var hasMount bool
					for _, vm := range buildIso.VolumeMounts {
						if vm.Name == "my-iso-overlay" && vm.MountPath == "/overlay-iso" {
							hasMount = true
						}
					}
					Expect(hasMount).To(BeTrue(), "build-iso should have my-iso-overlay mounted at /overlay-iso")
				})
			})

			When("overlayRootfsVolume is set", func() {
				BeforeEach(func() {
					artifact.Spec.Volumes = []corev1.Volume{
						{Name: "my-rootfs-overlay", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
					}
					artifact.Spec.Artifacts.OverlayRootfsVolume = "my-rootfs-overlay"
				})

				It("adds --overlay-rootfs flag and volume mount to build-iso", func() {
					pvc, err := r.createPVC(context.TODO(), artifact)
					Expect(err).ToNot(HaveOccurred())

					pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
					Expect(err).ToNot(HaveOccurred())

					buildIso := findContainerInPod(pod, "build-iso")
					Expect(buildIso).ToNot(BeNil())
					Expect(buildIso.Args[0]).To(ContainSubstring("--overlay-rootfs /overlay-rootfs"))

					var hasMount bool
					for _, vm := range buildIso.VolumeMounts {
						if vm.Name == "my-rootfs-overlay" && vm.MountPath == "/overlay-rootfs" {
							hasMount = true
						}
					}
					Expect(hasMount).To(BeTrue(), "build-iso should have my-rootfs-overlay mounted at /overlay-rootfs")
				})
			})

			When("both overlayISOVolume and overlayRootfsVolume are set", func() {
				BeforeEach(func() {
					artifact.Spec.Volumes = []corev1.Volume{
						{Name: "iso-ov", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
						{Name: "rootfs-ov", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
					}
					artifact.Spec.Artifacts.OverlayISOVolume = "iso-ov"
					artifact.Spec.Artifacts.OverlayRootfsVolume = "rootfs-ov"
				})

				It("includes both flags in build-iso command", func() {
					pvc, err := r.createPVC(context.TODO(), artifact)
					Expect(err).ToNot(HaveOccurred())

					pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
					Expect(err).ToNot(HaveOccurred())

					buildIso := findContainerInPod(pod, "build-iso")
					Expect(buildIso).ToNot(BeNil())
					Expect(buildIso.Args[0]).To(ContainSubstring("--overlay-iso /overlay-iso"))
					Expect(buildIso.Args[0]).To(ContainSubstring("--overlay-rootfs /overlay-rootfs"))
				})
			})

			When("no overlay bindings are set", func() {
				It("build-iso command has no overlay flags", func() {
					pvc, err := r.createPVC(context.TODO(), artifact)
					Expect(err).ToNot(HaveOccurred())

					pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
					Expect(err).ToNot(HaveOccurred())

					buildIso := findContainerInPod(pod, "build-iso")
					Expect(buildIso).ToNot(BeNil())
					Expect(buildIso.Args[0]).ToNot(ContainSubstring("--overlay-iso"))
					Expect(buildIso.Args[0]).ToNot(ContainSubstring("--overlay-rootfs"))
				})
			})
		})
	})

	Describe("Two-stage API (spec.image / spec.artifacts)", func() {
		When("spec.image.ref is set (pre-built image)", func() {
			BeforeEach(func() {
				artifact.Spec.Image = buildv1alpha2.ImageSpec{Ref: testImageName}
				artifact.Spec.Artifacts = &buildv1alpha2.ArtifactSpec{
					Arch:           "amd64",
					ISO:            true,
					CloudImage:     true,
					CloudConfigRef: &buildv1alpha2.SecretKeySelector{Name: "cloud-config", Key: "userdata"},
				}
			})

			It("adds image credentials for unpack container (AuroraBoot uses DOCKER_CONFIG, not ImagePullSecrets)", func() {
				artifact.Spec.Image.ImageCredentialsSecretRef = &buildv1alpha2.SecretKeySelector{Name: "my-registry-creds"}
				pvc, err := r.createPVC(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())

				pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
				Expect(err).ToNot(HaveOccurred())

				// ImagePullSecrets help kubelet pull the pod's container images; also include creds secret for consistency.
				Expect(pod.Spec.ImagePullSecrets).To(ContainElement(corev1.LocalObjectReference{Name: "my-registry-creds"}))

				// AuroraBoot unpack uses go-containerregistry DefaultKeychain → DOCKER_CONFIG. So we must mount credentials and set DOCKER_CONFIG on the unpack container.
				unpack := findInitContainerByName(pod, "pull-image-baseimage")
				Expect(unpack).ToNot(BeNil())
				var hasCredsMount bool
				for _, vm := range unpack.VolumeMounts {
					if vm.Name == imageCredentialsVolumeName && vm.MountPath == dockerCredsMountPath {
						hasCredsMount = true
						break
					}
				}
				Expect(hasCredsMount).To(BeTrue(), "unpack container must mount "+imageCredentialsVolumeName+" so AuroraBoot can pull private image.ref")
				var hasDockerConfig bool
				for _, e := range unpack.Env {
					if e.Name == "DOCKER_CONFIG" && e.Value == dockerCredsMountPath {
						hasDockerConfig = true
						break
					}
				}
				Expect(hasDockerConfig).To(BeTrue(), "unpack container must set DOCKER_CONFIG for AuroraBoot/DefaultKeychain")
			})

			It("uses image.ref for unpack and does not run buildah-build", func() {
				pvc, err := r.createPVC(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())

				pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
				Expect(err).ToNot(HaveOccurred())

				Expect(findInitContainerByName(pod, "buildah-build")).To(BeNil())
				unpack := findInitContainerByName(pod, "pull-image-baseimage")
				Expect(unpack).ToNot(BeNil())
				Expect(unpack.Args[0]).To(ContainSubstring(testImageName))
			})

			It("includes build-iso and build-cloud-image from artifacts", func() {
				pvc, err := r.createPVC(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())

				pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
				Expect(err).ToNot(HaveOccurred())

				Expect(findContainerInPod(pod, "build-iso")).ToNot(BeNil())
				Expect(findContainerByName(pod, "build-cloud-image")).ToNot(BeNil())
			})
		})

		When("spec.artifacts.uki is set (UKI signed artifacts)", func() {
			BeforeEach(func() {
				artifact.Spec.Image = buildv1alpha2.ImageSpec{Ref: testImageName}
				artifact.Spec.Artifacts = &buildv1alpha2.ArtifactSpec{
					UKI: &buildv1alpha2.UKISpec{
						ISO:        true,
						KeysVolume: ukiKeysVolumeName,
					},
				}
				artifact.Spec.Volumes = []corev1.Volume{
					{Name: ukiKeysVolumeName, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				}
			})

			It("adds build-uki-iso container with keys volume mount and flags, no build-iso", func() {
				pvc, err := r.createPVC(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())

				pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
				Expect(err).ToNot(HaveOccurred())

				Expect(findContainerInPod(pod, "build-iso")).To(BeNil(), "should not run build-iso when uki.iso is requested")
				buildUKI := findContainerInPod(pod, "build-uki-iso")
				Expect(buildUKI).ToNot(BeNil())
				Expect(buildUKI.Args[0]).To(ContainSubstring("build-uki"))
				Expect(buildUKI.Args[0]).To(ContainSubstring("--output-type iso"))
				Expect(buildUKI.Args[0]).To(ContainSubstring("--name "+artifact.Name+"-uki"), "UKI outputs use distinct basename to avoid collision with unsigned ISO")
				Expect(buildUKI.Args[0]).To(ContainSubstring("--public-keys " + ukiKeysMountPath))
				Expect(buildUKI.Args[0]).To(ContainSubstring("--tpm-pcr-private-key " + ukiKeysMountPath + "/tpm2-pcr-private.pem"))
				Expect(buildUKI.Args[0]).To(ContainSubstring("--sb-key " + ukiKeysMountPath + "/db.key"))
				Expect(buildUKI.Args[0]).To(ContainSubstring("--sb-cert " + ukiKeysMountPath + "/db.pem"))

				var hasKeysMount bool
				for _, vm := range buildUKI.VolumeMounts {
					if vm.Name == ukiKeysVolumeName && vm.MountPath == ukiKeysMountPath {
						hasKeysMount = true
						break
					}
				}
				Expect(hasKeysMount).To(BeTrue(),
					"build-uki-iso should have %s volume mounted at %s", ukiKeysVolumeName, ukiKeysMountPath)
			})

			It("adds build-uki-container container with keys volume mount and flags, no build-iso", func() {
				artifact.Spec.Artifacts.UKI = &buildv1alpha2.UKISpec{
					Container:  true,
					KeysVolume: ukiKeysVolumeName,
				}

				pvc, err := r.createPVC(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())

				pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
				Expect(err).ToNot(HaveOccurred())

				Expect(findContainerInPod(pod, "build-iso")).To(BeNil(), "should not run build-iso when uki.container is requested")
				buildUKI := findContainerInPod(pod, "build-uki-container")
				Expect(buildUKI).ToNot(BeNil())
				Expect(buildUKI.Args[0]).To(ContainSubstring("build-uki"))
				Expect(buildUKI.Args[0]).To(ContainSubstring("--output-type container"))
				Expect(buildUKI.Args[0]).To(ContainSubstring("--name "+artifact.Name+"-uki"), "UKI outputs use distinct basename to avoid collision with unsigned ISO")
				Expect(buildUKI.Args[0]).To(ContainSubstring("--public-keys " + ukiKeysMountPath))
				Expect(buildUKI.Args[0]).To(ContainSubstring("--tpm-pcr-private-key " + ukiKeysMountPath + "/tpm2-pcr-private.pem"))
				Expect(buildUKI.Args[0]).To(ContainSubstring("--sb-key " + ukiKeysMountPath + "/db.key"))
				Expect(buildUKI.Args[0]).To(ContainSubstring("--sb-cert " + ukiKeysMountPath + "/db.pem"))

				var hasKeysMount bool
				for _, vm := range buildUKI.VolumeMounts {
					if vm.Name == ukiKeysVolumeName && vm.MountPath == ukiKeysMountPath {
						hasKeysMount = true
						break
					}
				}
				Expect(hasKeysMount).To(BeTrue(),
					"build-uki-container should have %s volume mounted at %s", ukiKeysVolumeName, ukiKeysMountPath)
			})

			It("adds build-uki-uki container (raw EFI) with keys volume mount and flags, no build-iso", func() {
				artifact.Spec.Artifacts.UKI = &buildv1alpha2.UKISpec{
					EFI:        true,
					KeysVolume: ukiKeysVolumeName,
				}

				pvc, err := r.createPVC(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())

				pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
				Expect(err).ToNot(HaveOccurred())

				Expect(findContainerInPod(pod, "build-iso")).To(BeNil(), "should not run build-iso when uki.efi is requested")
				// EFI output uses auroraboot --output-type uki, so container name is build-uki-uki
				buildUKI := findContainerInPod(pod, "build-uki-uki")
				Expect(buildUKI).ToNot(BeNil())
				Expect(buildUKI.Args[0]).To(ContainSubstring("build-uki"))
				Expect(buildUKI.Args[0]).To(ContainSubstring("--output-type uki"))
				Expect(buildUKI.Args[0]).To(ContainSubstring("--name "+artifact.Name+"-uki"), "UKI outputs use distinct basename to avoid collision with unsigned ISO")
				Expect(buildUKI.Args[0]).To(ContainSubstring("--public-keys " + ukiKeysMountPath))
				Expect(buildUKI.Args[0]).To(ContainSubstring("--tpm-pcr-private-key " + ukiKeysMountPath + "/tpm2-pcr-private.pem"))
				Expect(buildUKI.Args[0]).To(ContainSubstring("--sb-key " + ukiKeysMountPath + "/db.key"))
				Expect(buildUKI.Args[0]).To(ContainSubstring("--sb-cert " + ukiKeysMountPath + "/db.pem"))

				var hasKeysMount bool
				for _, vm := range buildUKI.VolumeMounts {
					if vm.Name == ukiKeysVolumeName && vm.MountPath == ukiKeysMountPath {
						hasKeysMount = true
						break
					}
				}
				Expect(hasKeysMount).To(BeTrue(),
					"build-uki-uki should have %s volume mounted at %s", ukiKeysVolumeName, ukiKeysMountPath)
			})
		})

		When("spec.artifacts.overlayISOVolume and overlayRootfsVolume are set", func() {
			BeforeEach(func() {
				artifact.Spec.Image = buildv1alpha2.ImageSpec{Ref: testImageName}
				artifact.Spec.Artifacts = &buildv1alpha2.ArtifactSpec{
					ISO:                 true,
					OverlayISOVolume:    "iso-overlay",
					OverlayRootfsVolume: "rootfs-overlay",
				}
				artifact.Spec.Volumes = []corev1.Volume{
					{Name: "iso-overlay", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
					{Name: "rootfs-overlay", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				}
			})

			It("adds overlay flags and volume mounts to build-iso", func() {
				pvc, err := r.createPVC(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())

				pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
				Expect(err).ToNot(HaveOccurred())

				buildIso := findContainerInPod(pod, "build-iso")
				Expect(buildIso).ToNot(BeNil())
				Expect(buildIso.Args[0]).To(ContainSubstring("--overlay-iso /overlay-iso"))
				Expect(buildIso.Args[0]).To(ContainSubstring("--overlay-rootfs /overlay-rootfs"))

				var hasISO, hasRootfs bool
				for _, vm := range buildIso.VolumeMounts {
					if vm.Name == "iso-overlay" && vm.MountPath == "/overlay-iso" {
						hasISO = true
					}
					if vm.Name == "rootfs-overlay" && vm.MountPath == "/overlay-rootfs" {
						hasRootfs = true
					}
				}
				Expect(hasISO).To(BeTrue())
				Expect(hasRootfs).To(BeTrue())
			})
		})

		When("spec.image.ociSpec with buildContextVolume is set", func() {
			BeforeEach(func() {
				secretName := artifact.Name + "-ocispec"
				_, err := clientset.CoreV1().Secrets(namespace).Create(context.TODO(),
					&corev1.Secret{
						ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: namespace},
						StringData: map[string]string{OCISpecSecretKey: "FROM ubuntu"},
						Type:       "Opaque",
					}, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())

				artifact.Spec.Image = buildv1alpha2.ImageSpec{
					OCISpec: &buildv1alpha2.OCISpec{
						Ref:                &buildv1alpha2.SecretKeySelector{Name: secretName, Key: OCISpecSecretKey},
						BuildContextVolume: "build-ctx",
					},
				}
				artifact.Spec.Artifacts = &buildv1alpha2.ArtifactSpec{ISO: true}
				artifact.Spec.Volumes = []corev1.Volume{
					{Name: "build-ctx", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				}
			})

			It("mounts buildContextVolume at /workspace on buildah-build", func() {
				pvc, err := r.createPVC(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())

				pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
				Expect(err).ToNot(HaveOccurred())

				buildah := findInitContainerByName(pod, "buildah-build")
				Expect(buildah).ToNot(BeNil())
				var hasCtx bool
				for _, vm := range buildah.VolumeMounts {
					if vm.Name == "build-ctx" && vm.MountPath == buildContextMountPath {
						hasCtx = true
						break
					}
				}
				Expect(hasCtx).To(BeTrue(), "buildah-build should have build-ctx mounted at /workspace")
			})

			It("adds image credentials volume and mounts it on buildah-build for pull when credentials ref set without push", func() {
				artifact.Spec.Image.ImageCredentialsSecretRef = &buildv1alpha2.SecretKeySelector{Name: "registry-creds"}
				// Push false: we only need credentials for pulling base image.
				artifact.Spec.Image.Push = false

				pvc, err := r.createPVC(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())

				pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
				Expect(err).ToNot(HaveOccurred())

				var hasCredsVol bool
				for _, v := range pod.Spec.Volumes {
					if v.Name == imageCredentialsVolumeName {
						hasCredsVol = true
						break
					}
				}
				Expect(hasCredsVol).To(BeTrue(), "credentials volume should be present for buildah-build to pull base image")

				buildah := findInitContainerByName(pod, "buildah-build")
				Expect(buildah).ToNot(BeNil())
				var hasCredsMount bool
				for _, vm := range buildah.VolumeMounts {
					if vm.Name == imageCredentialsVolumeName && vm.MountPath == dockerCredsMountPath {
						hasCredsMount = true
						break
					}
				}
				Expect(hasCredsMount).To(BeTrue(), "buildah-build should mount credentials at /root/.docker for pull")
				var hasDockerConfig bool
				for _, e := range buildah.Env {
					if e.Name == "DOCKER_CONFIG" && e.Value == dockerCredsMountPath {
						hasDockerConfig = true
						break
					}
				}
				Expect(hasDockerConfig).To(BeTrue(), "buildah-build should have DOCKER_CONFIG for pull")
			})
		})

		When("spec.image.buildOptions is set (default OCI build / buildOptions only)", func() {
			BeforeEach(func() {
				artifact.Spec.Image = buildv1alpha2.ImageSpec{
					BuildOptions: &buildv1alpha2.BuildOptions{Version: "v3.6.0", BaseImage: "ubuntu:22.04"},
				}
				artifact.Spec.Artifacts = &buildv1alpha2.ArtifactSpec{ISO: true}
			})

			It("startBuild succeeds and creates a pod with OCI build-args", func() {
				// Refresh artifact so we have latest ResourceVersion (e.g. if a controller added finalizer).
				Expect(r.Get(context.TODO(), client.ObjectKeyFromObject(artifact), artifact)).To(Succeed())
				result, err := r.startBuild(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())
				Expect(result.RequeueAfter).To(BeZero())

				var pods corev1.PodList
				Expect(r.List(context.TODO(), &pods, &client.ListOptions{
					LabelSelector: labels.SelectorFromSet(labels.Set{artifactLabel: artifact.Name}),
				})).To(Succeed())
				Expect(pods.Items).ToNot(BeEmpty())
				buildah := findInitContainerByName(&pods.Items[0], "buildah-build")
				Expect(buildah).ToNot(BeNil())
				// Build args are embedded in the shell script (Args[0]) for Buildah.
				Expect(buildah.Args[0]).To(ContainSubstring("--build-arg VERSION=v3.6.0"))
			})
		})
	})

	Describe("Spec Validation in startBuild", func() {
		BeforeEach(func() {
			artifact.Spec.Image = buildv1alpha2.ImageSpec{Ref: testImageName}
			artifact.Spec.Artifacts = &buildv1alpha2.ArtifactSpec{ISO: true}
		})

		When("artifacts.overlayISOVolume references a volume not in spec.volumes", func() {
			BeforeEach(func() {
				artifact.Spec.Artifacts.OverlayISOVolume = "nonexistent-volume"
			})

			It("records the reason in status and does not create a PVC", func() {
				result, err := r.startBuild(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())
				Expect(result.RequeueAfter).To(BeZero())

				got := &buildv1alpha2.OSArtifact{}
				Expect(r.Get(context.TODO(), client.ObjectKeyFromObject(artifact), got)).To(Succeed())
				Expect(got.Status.Phase).To(BeEquivalentTo(buildv1alpha2.Error))
				Expect(got.Status.Message).To(ContainSubstring("overlayISOVolume"))

				var pvcs corev1.PersistentVolumeClaimList
				Expect(r.List(context.TODO(), &pvcs, &client.ListOptions{
					LabelSelector: labels.SelectorFromSet(labels.Set{
						artifactLabel: artifact.Name,
					}),
				})).To(Succeed())
				Expect(pvcs.Items).To(BeEmpty())
			})
		})

		When("a volume uses a reserved name", func() {
			BeforeEach(func() {
				artifact.Spec.Volumes = []corev1.Volume{
					{
						Name:         "artifacts",
						VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
					},
				}
			})

			It("records the reason in status and does not create a PVC", func() {
				result, err := r.startBuild(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())
				Expect(result.RequeueAfter).To(BeZero())

				got := &buildv1alpha2.OSArtifact{}
				Expect(r.Get(context.TODO(), client.ObjectKeyFromObject(artifact), got)).To(Succeed())
				Expect(got.Status.Phase).To(BeEquivalentTo(buildv1alpha2.Error))
				Expect(got.Status.Message).To(ContainSubstring("reserved"))

				var pvcs corev1.PersistentVolumeClaimList
				Expect(r.List(context.TODO(), &pvcs, &client.ListOptions{
					LabelSelector: labels.SelectorFromSet(labels.Set{
						artifactLabel: artifact.Name,
					}),
				})).To(Succeed())
				Expect(pvcs.Items).To(BeEmpty())
			})
		})

		When("spec is valid", func() {
			BeforeEach(func() {
				artifact.Spec.Volumes = []corev1.Volume{
					{Name: "my-vol", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				}
				artifact.Spec.Artifacts.OverlayISOVolume = "my-vol"
			})

			It("does not return a validation error", func() {
				Expect(artifact.Spec.Validate()).ToNot(HaveOccurred())
			})
		})
	})

	Describe("OCI build templating", func() {
		var ocispecSecretName string
		var renderedSecretName string
		var valuesSecretName string

		BeforeEach(func() {
			ocispecSecretName = artifact.Name + "-ocispec"
			renderedSecretName = artifact.Name + "-rendered-ocispec"
			valuesSecretName = artifact.Name + "-template-values"

			_, err := clientset.CoreV1().Secrets(namespace).Create(context.TODO(),
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      ocispecSecretName,
						Namespace: namespace,
					},
					StringData: map[string]string{
						OCISpecSecretKey: "FROM {{ .BaseImage }}\nRUN {{ .InstallCmd }}\n",
					},
					Type: "Opaque",
				}, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			artifact.Spec.Image = buildv1alpha2.ImageSpec{
				OCISpec: &buildv1alpha2.OCISpec{
					Ref: &buildv1alpha2.SecretKeySelector{Name: ocispecSecretName, Key: OCISpecSecretKey},
				},
			}
		})

		When("a Secret with template values is referenced", func() {
			BeforeEach(func() {
				_, err := clientset.CoreV1().Secrets(namespace).Create(context.TODO(),
					&corev1.Secret{
						ObjectMeta: metav1.ObjectMeta{
							Name:      valuesSecretName,
							Namespace: namespace,
						},
						StringData: map[string]string{
							"BaseImage":  "opensuse/leap:15.6",
							"InstallCmd": "zypper install -y curl",
						},
						Type: "Opaque",
					}, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())

				artifact.Spec.Image.OCISpec.TemplateValuesFrom = &buildv1alpha2.SecretKeySelector{Name: valuesSecretName}
			})

			It("renders the OCI build definition with Secret values", func() {
				err := r.resolveFinalOCISpec(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())

				// The rendered Secret should exist
				renderedSecret, err := clientset.CoreV1().Secrets(namespace).Get(
					context.TODO(), renderedSecretName, metav1.GetOptions{},
				)
				Expect(err).ToNot(HaveOccurred())

				rendered := string(renderedSecret.Data[OCISpecSecretKey])
				Expect(rendered).To(Equal("FROM opensuse/leap:15.6\nRUN zypper install -y curl\n"))
			})

			It("updates the rendered Secret when the values Secret changes", func() {
				err := r.resolveFinalOCISpec(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())

				// Update the values Secret
				valuesSecret, err := clientset.CoreV1().Secrets(namespace).Get(
					context.TODO(), valuesSecretName, metav1.GetOptions{},
				)
				Expect(err).ToNot(HaveOccurred())
				valuesSecret.StringData = map[string]string{
					"BaseImage":  "alpine:3.18",
					"InstallCmd": "zypper install -y curl",
				}
				_, err = clientset.CoreV1().Secrets(namespace).Update(
					context.TODO(), valuesSecret, metav1.UpdateOptions{},
				)
				Expect(err).ToNot(HaveOccurred())

				// Reset in-memory mutation to simulate a new reconciliation
				artifact.Spec.Image.OCISpec.Ref.Name = ocispecSecretName
				artifact.Spec.Image.OCISpec.TemplateValuesFrom = &buildv1alpha2.SecretKeySelector{Name: valuesSecretName}

				err = r.resolveFinalOCISpec(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())

				renderedSecret, err := clientset.CoreV1().Secrets(namespace).Get(
					context.TODO(), renderedSecretName, metav1.GetOptions{},
				)
				Expect(err).ToNot(HaveOccurred())

				rendered := string(renderedSecret.Data[OCISpecSecretKey])
				Expect(rendered).To(Equal("FROM alpine:3.18\nRUN zypper install -y curl\n"))
			})
		})

		When("a Secret with template values is referenced with a key", func() {
			BeforeEach(func() {
				_, err := clientset.CoreV1().Secrets(namespace).Create(context.TODO(),
					&corev1.Secret{
						ObjectMeta: metav1.ObjectMeta{
							Name:      valuesSecretName,
							Namespace: namespace,
						},
						StringData: map[string]string{
							"BaseImage":  "opensuse/leap:15.6",
							"InstallCmd": "zypper install -y curl",
						},
						Type: "Opaque",
					}, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())
			})

			It("only uses the selected Secret entry as a template value", func() {
				artifact.Spec.Image.OCISpec.TemplateValuesFrom = &buildv1alpha2.SecretKeySelector{
					Name: valuesSecretName,
					Key:  "BaseImage",
				}

				err := r.resolveFinalOCISpec(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())

				renderedSecret, err := clientset.CoreV1().Secrets(namespace).Get(
					context.TODO(), renderedSecretName, metav1.GetOptions{},
				)
				Expect(err).ToNot(HaveOccurred())

				rendered := string(renderedSecret.Data[OCISpecSecretKey])
				Expect(rendered).To(Equal("FROM opensuse/leap:15.6\nRUN \n"))
			})

			It("returns an error when the selected key is missing", func() {
				artifact.Spec.Image.OCISpec.TemplateValuesFrom = &buildv1alpha2.SecretKeySelector{
					Name: valuesSecretName,
					Key:  "Missing",
				}

				err := r.resolveFinalOCISpec(context.TODO(), artifact)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring(
					fmt.Sprintf("key %q not found in template values secret %q", "Missing", valuesSecretName),
				))
			})
		})

		When("inline template values are provided", func() {
			BeforeEach(func() {
				artifact.Spec.Image.OCISpec.TemplateValues = map[string]string{
					"BaseImage":  "alpine:3.18",
					"InstallCmd": "apk add curl",
				}
			})

			It("renders the OCI build definition with inline values", func() {
				err := r.resolveFinalOCISpec(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())

				renderedSecret, err := clientset.CoreV1().Secrets(namespace).Get(
					context.TODO(), renderedSecretName, metav1.GetOptions{},
				)
				Expect(err).ToNot(HaveOccurred())

				rendered := string(renderedSecret.Data[OCISpecSecretKey])
				Expect(rendered).To(Equal("FROM alpine:3.18\nRUN apk add curl\n"))
			})
		})

		When("both inline and Secret values are provided", func() {
			BeforeEach(func() {
				_, err := clientset.CoreV1().Secrets(namespace).Create(context.TODO(),
					&corev1.Secret{
						ObjectMeta: metav1.ObjectMeta{
							Name:      valuesSecretName,
							Namespace: namespace,
						},
						StringData: map[string]string{
							"BaseImage":  "opensuse/leap:15.6",
							"InstallCmd": "zypper install -y curl",
						},
						Type: "Opaque",
					}, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())

				artifact.Spec.Image.OCISpec.TemplateValuesFrom = &buildv1alpha2.SecretKeySelector{Name: valuesSecretName}
				// Inline values override Secret values
				artifact.Spec.Image.OCISpec.TemplateValues = map[string]string{"BaseImage": "alpine:3.18"}
			})

			It("inline values take precedence over Secret values", func() {
				err := r.resolveFinalOCISpec(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())

				renderedSecret, err := clientset.CoreV1().Secrets(namespace).Get(
					context.TODO(), renderedSecretName, metav1.GetOptions{},
				)
				Expect(err).ToNot(HaveOccurred())

				rendered := string(renderedSecret.Data[OCISpecSecretKey])
				// BaseImage from inline, InstallCmd from Secret
				Expect(rendered).To(Equal("FROM alpine:3.18\nRUN zypper install -y curl\n"))
			})
		})

		When("no template values are provided", func() {
			It("renders template variables as empty strings", func() {
				err := r.resolveFinalOCISpec(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())

				renderedSecret, err := clientset.CoreV1().Secrets(namespace).Get(
					context.TODO(), renderedSecretName, metav1.GetOptions{},
				)
				Expect(err).ToNot(HaveOccurred())

				rendered := string(renderedSecret.Data[OCISpecSecretKey])
				Expect(rendered).To(Equal("FROM \nRUN \n"))
			})
		})

		When("a Secret with the rendered name already exists", func() {
			When("the Secret is owned by a different OSArtifact", func() {
				JustBeforeEach(func() {
					// Create another OSArtifact in K8s so the garbage collector
					// doesn't orphan-collect the Secret before the test runs.
					otherArtifact := &buildv1alpha2.OSArtifact{
						TypeMeta: metav1.TypeMeta{
							Kind:       "OSArtifact",
							APIVersion: buildv1alpha2.GroupVersion.String(),
						},
						ObjectMeta: metav1.ObjectMeta{
							Namespace: namespace,
							Name:      "other-artifact",
						},
						Spec: buildv1alpha2.OSArtifactSpec{
							Image:     buildv1alpha2.ImageSpec{Ref: "quay.io/fake:1"},
							Artifacts: &buildv1alpha2.ArtifactSpec{},
						},
					}

					k8s := dynamic.NewForConfigOrDie(restConfig)
					artifacts := k8s.Resource(
						schema.GroupVersionResource{
							Group:    buildv1alpha2.GroupVersion.Group,
							Version:  buildv1alpha2.GroupVersion.Version,
							Resource: "osartifacts",
						},
					).Namespace(namespace)
					uOther := unstructured.Unstructured{}
					uOther.Object, _ = runtime.DefaultUnstructuredConverter.ToUnstructured(otherArtifact)
					resp, err := artifacts.Create(context.TODO(), &uOther, metav1.CreateOptions{})
					Expect(err).ToNot(HaveOccurred())
					err = runtime.DefaultUnstructuredConverter.FromUnstructured(resp.Object, otherArtifact)
					Expect(err).ToNot(HaveOccurred())

					// Create an existing Secret owned by the other OSArtifact
					// Note: Use the same name pattern that would be generated
					_, err = clientset.CoreV1().Secrets(namespace).Create(context.TODO(),
						&corev1.Secret{
							ObjectMeta: metav1.ObjectMeta{
								Name:      renderedSecretName,
								Namespace: namespace,
								OwnerReferences: []metav1.OwnerReference{
									{
										APIVersion: otherArtifact.APIVersion,
										Kind:       otherArtifact.Kind,
										Name:       otherArtifact.Name,
										UID:        otherArtifact.UID,
										Controller: boolPtr(true),
									},
								},
							},
							StringData: map[string]string{
								OCISpecSecretKey: "FROM other-image",
							},
							Type: "Opaque",
						}, metav1.CreateOptions{})
					Expect(err).ToNot(HaveOccurred())
				})

				It("refuses to update the Secret and returns an error", func() {
					err := r.resolveFinalOCISpec(context.TODO(), artifact)
					Expect(err).To(HaveOccurred())
					Expect(err.Error()).To(ContainSubstring("already exists and is not owned by this OSArtifact"))
					Expect(err.Error()).To(ContainSubstring(string(artifact.UID)))
				})
			})

			When("the Secret is not owned by any OSArtifact", func() {
				BeforeEach(func() {
					// Create an existing Secret without an owner
					_, err := clientset.CoreV1().Secrets(namespace).Create(context.TODO(),
						&corev1.Secret{
							ObjectMeta: metav1.ObjectMeta{
								Name:      renderedSecretName,
								Namespace: namespace,
							},
							StringData: map[string]string{
								OCISpecSecretKey: "FROM unrelated-image",
							},
							Type: "Opaque",
						}, metav1.CreateOptions{})
					Expect(err).ToNot(HaveOccurred())
				})

				It("refuses to update the Secret and returns an error", func() {
					err := r.resolveFinalOCISpec(context.TODO(), artifact)
					Expect(err).To(HaveOccurred())
					Expect(err.Error()).To(ContainSubstring("already exists and is not owned by this OSArtifact"))
				})
			})

			When("the Secret is owned by this OSArtifact", func() {
				JustBeforeEach(func() {
					// Create a Secret owned by this artifact (must run after JustBeforeEach
					// that creates the artifact in K8s, so artifact.UID is populated)
					_, err := clientset.CoreV1().Secrets(namespace).Create(context.TODO(),
						&corev1.Secret{
							ObjectMeta: metav1.ObjectMeta{
								Name:      renderedSecretName,
								Namespace: namespace,
								OwnerReferences: []metav1.OwnerReference{
									{
										APIVersion: artifact.APIVersion,
										Kind:       artifact.Kind,
										Name:       artifact.Name,
										UID:        artifact.UID,
										Controller: boolPtr(true),
									},
								},
							},
							StringData: map[string]string{
								OCISpecSecretKey: "FROM old-image",
							},
							Type: "Opaque",
						}, metav1.CreateOptions{})
					Expect(err).ToNot(HaveOccurred())

					// Setup inline values for this test
					artifact.Spec.Image.OCISpec.TemplateValues = map[string]string{
						"BaseImage":  "alpine:3.18",
						"InstallCmd": "apk add curl",
					}
				})

				It("updates the Secret successfully", func() {
					err := r.resolveFinalOCISpec(context.TODO(), artifact)
					Expect(err).ToNot(HaveOccurred())

					renderedSecret, err := clientset.CoreV1().Secrets(namespace).Get(
						context.TODO(), renderedSecretName, metav1.GetOptions{},
					)
					Expect(err).ToNot(HaveOccurred())

					rendered := string(renderedSecret.Data[OCISpecSecretKey])
					Expect(rendered).To(Equal("FROM alpine:3.18\nRUN apk add curl\n"))
				})
			})
		})

		When("the image.ociSpec.ref key is omitted", func() {
			BeforeEach(func() {
				artifact.Spec.Image.OCISpec.Ref.Key = ""
			})

			It("defaults to reading the ociSpec key from the Secret", func() {
				err := r.resolveFinalOCISpec(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())

				renderedSecret, err := clientset.CoreV1().Secrets(namespace).Get(
					context.TODO(), renderedSecretName, metav1.GetOptions{},
				)
				Expect(err).ToNot(HaveOccurred())

				rendered := string(renderedSecret.Data[OCISpecSecretKey])
				Expect(rendered).To(Equal("FROM \nRUN \n"))
			})
		})
	})

	Describe("Auroraboot Commands", func() {
		BeforeEach(func() {
			artifact.Spec.Image = buildv1alpha2.ImageSpec{Ref: testImageName}
			artifact.Spec.Artifacts = &buildv1alpha2.ArtifactSpec{}
		})

		When("CloudImage is enabled", func() {
			BeforeEach(func() {
				artifact.Spec.Artifacts.CloudImage = true
			})

			It("creates build-cloud-image container with correct auroraboot command", func() {
				testContainerCommand("build-cloud-image", []string{
					"auroraboot --debug --set 'disk.raw=true'",
					"--set 'state_dir=/artifacts'",
					"dir:/rootfs",
					fmt.Sprintf("file=$(ls /artifacts/*.raw 2>/dev/null | head -n1) && [ -n \"$file\" ] && mv \"$file\" /artifacts/%s.raw",
						artifact.Name),
				})
			})

			When("DiskSize is set", func() {
				BeforeEach(func() {
					artifact.Spec.Artifacts.DiskSize = "32768"
				})

				It("passes disk.size to auroraboot via --set flag instead of EXTEND env var", func() {
					pvc, err := r.createPVC(context.TODO(), artifact)
					Expect(err).ToNot(HaveOccurred())

					pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
					Expect(err).ToNot(HaveOccurred())

					container := findContainerByName(pod, "build-cloud-image")
					Expect(container).ToNot(BeNil())
					Expect(container.Args).To(HaveLen(1))
					Expect(container.Args[0]).To(ContainSubstring("--set 'disk.size=32768'"))

					// Ensure the deprecated EXTEND env var is not used
					for _, env := range container.Env {
						Expect(env.Name).ToNot(Equal("EXTEND"))
					}
				})
			})

			When("DiskSize is not set", func() {
				It("does not include disk.size in auroraboot command", func() {
					pvc, err := r.createPVC(context.TODO(), artifact)
					Expect(err).ToNot(HaveOccurred())

					pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
					Expect(err).ToNot(HaveOccurred())

					container := findContainerByName(pod, "build-cloud-image")
					Expect(container).ToNot(BeNil())
					Expect(container.Args).To(HaveLen(1))
					Expect(container.Args[0]).ToNot(ContainSubstring("disk.size"))
				})
			})

			When("CloudConfigRef is set", func() {
				It("includes cloud-config flag in auroraboot command", func() {
					testCloudConfigInclusion("build-cloud-image")
				})
			})
		})

		When("Netboot is enabled", func() {
			BeforeEach(func() {
				artifact.Spec.Artifacts.Netboot = true
				artifact.Spec.Artifacts.ISO = true
			})

			It("creates build-netboot container with correct auroraboot netboot command", func() {
				pvc, err := r.createPVC(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())

				pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
				Expect(err).ToNot(HaveOccurred())

				var netbootContainer *corev1.Container
				for i := range pod.Spec.Containers {
					if pod.Spec.Containers[i].Name == "build-netboot" {
						netbootContainer = &pod.Spec.Containers[i]
						break
					}
				}
				Expect(netbootContainer).ToNot(BeNil())
				Expect(netbootContainer.Args).To(HaveLen(1))
				Expect(netbootContainer.Args[0]).To(ContainSubstring("auroraboot --debug netboot"))
				Expect(netbootContainer.Args[0]).To(ContainSubstring(fmt.Sprintf("/artifacts/%s.iso", artifact.Name)))
				Expect(netbootContainer.Args[0]).To(ContainSubstring("/artifacts"))
				Expect(netbootContainer.Args[0]).To(ContainSubstring(artifact.Name))
			})
		})

		When("AzureImage is enabled", func() {
			BeforeEach(func() {
				artifact.Spec.Artifacts.AzureImage = true
			})

			It("creates build-azure-cloud-image container with correct auroraboot command", func() {
				testContainerCommand("build-azure-cloud-image", []string{
					"auroraboot --debug --set 'disk.vhd=true'",
					"--set 'state_dir=/artifacts'",
					"dir:/rootfs",
					fmt.Sprintf("file=$(ls /artifacts/*.vhd 2>/dev/null | head -n1) && [ -n \"$file\" ] && mv \"$file\" /artifacts/%s.vhd",
						artifact.Name),
				})
			})

			When("CloudConfigRef is set", func() {
				It("includes cloud-config flag in auroraboot command", func() {
					testCloudConfigInclusion("build-azure-cloud-image")
				})
			})
		})

		When("GCEImage is enabled", func() {
			BeforeEach(func() {
				artifact.Spec.Artifacts.GCEImage = true
			})

			It("creates build-gce-cloud-image container with correct auroraboot command", func() {
				testContainerCommand("build-gce-cloud-image", []string{
					"auroraboot --debug --set 'disk.gce=true'",
					"--set 'state_dir=/artifacts'",
					"dir:/rootfs",
					fmt.Sprintf("file=$(ls /artifacts/*.raw.gce.tar.gz 2>/dev/null | head -n1) && [ -n \"$file\" ] && "+
						"mv \"$file\" /artifacts/%s.gce.tar.gz",
						artifact.Name),
				})
			})

			When("CloudConfigRef is set", func() {
				It("includes cloud-config flag in auroraboot command", func() {
					testCloudConfigInclusion("build-gce-cloud-image")
				})
			})
		})
	})

	Describe("Resources", func() {
		When("spec.resources is set", func() {
			BeforeEach(func() {
				artifact.Spec.Image = buildv1alpha2.ImageSpec{Ref: testImageName}
				artifact.Spec.Artifacts = &buildv1alpha2.ArtifactSpec{ISO: true}
				artifact.Spec.Resources = buildv1alpha2.ResourcesSpec{
					ISO: &corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("50m"),
							corev1.ResourceMemory: resource.MustParse("256Mi"),
						},
						Limits: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("500m"),
							corev1.ResourceMemory: resource.MustParse("512Mi"),
						},
					},
					Pod: &corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("1"),
						},
					},
				}
			})

			It("applies per-kind resources to the corresponding container", func() {
				pvc, err := r.createPVC(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())

				pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
				Expect(err).ToNot(HaveOccurred())
				Expect(pod.Spec.Resources.Requests.Cpu().String()).To(Equal("1"))

				// build-iso container should have ISO resources
				buildISO := findContainerInPod(pod, "build-iso")
				Expect(buildISO).ToNot(BeNil())
				Expect(buildISO.Resources.Requests).ToNot(BeNil())
				Expect(buildISO.Resources.Requests.Cpu().String()).To(Equal("50m"))
				Expect(buildISO.Resources.Requests.Memory().String()).To(Equal("256Mi"))
				Expect(buildISO.Resources.Limits.Cpu().String()).To(Equal("500m"))
				Expect(buildISO.Resources.Limits.Memory().String()).To(Equal("512Mi"))
			})

			It("applies pod-level resources to the pod spec", func() {
				pvc, err := r.createPVC(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())

				pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
				Expect(err).ToNot(HaveOccurred())

				// Pod-level resources are set via builderPodLevelResources
				Expect(pod.Spec.Resources).ToNot(BeNil())
				Expect(pod.Spec.Resources.Requests.Cpu().String()).To(Equal("1"))
			})
		})

		When("spec.resources.cloudImage is set", func() {
			BeforeEach(func() {
				artifact.Spec.Image = buildv1alpha2.ImageSpec{Ref: testImageName}
				artifact.Spec.Artifacts = &buildv1alpha2.ArtifactSpec{CloudImage: true}
				artifact.Spec.Resources.CloudImage = &corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("500m"),
						corev1.ResourceMemory: resource.MustParse("256Mi"),
					},
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("1"),
						corev1.ResourceMemory: resource.MustParse("512Mi"),
					},
				}
			})

			It("applies cloudImage resources to the build-cloud-image container", func() {
				pvc, err := r.createPVC(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())

				pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
				Expect(err).ToNot(HaveOccurred())

				cloudImage := findContainerInPod(pod, "build-cloud-image")
				Expect(cloudImage).ToNot(BeNil())
				Expect(cloudImage.Resources.Requests.Cpu().String()).To(Equal("500m"))
				Expect(cloudImage.Resources.Limits.Cpu().String()).To(Equal("1"))
				Expect(cloudImage.Resources.Requests.Memory().String()).To(Equal("256Mi"))
				Expect(cloudImage.Resources.Limits.Memory().String()).To(Equal("512Mi"))
			})
		})

		When("spec.resources.azureImage is set", func() {
			BeforeEach(func() {
				artifact.Spec.Image = buildv1alpha2.ImageSpec{Ref: testImageName}
				artifact.Spec.Artifacts = &buildv1alpha2.ArtifactSpec{AzureImage: true}
				artifact.Spec.Resources.AzureImage = &corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("500m"),
					},
				}
			})

			It("applies azureImage resources to the build-azure-cloud-image container", func() {
				pvc, err := r.createPVC(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())

				pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
				Expect(err).ToNot(HaveOccurred())

				azureImage := findContainerInPod(pod, "build-azure-cloud-image")
				Expect(azureImage).ToNot(BeNil())
				Expect(azureImage.Resources.Requests.Cpu().String()).To(Equal("500m"))
			})
		})

		When("spec.resources.gceImage is set", func() {
			BeforeEach(func() {
				artifact.Spec.Image = buildv1alpha2.ImageSpec{Ref: testImageName}
				artifact.Spec.Artifacts = &buildv1alpha2.ArtifactSpec{GCEImage: true}
				artifact.Spec.Resources.GCEImage = &corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceMemory: resource.MustParse("256Mi"),
					},
				}
			})

			It("applies gceImage resources to the build-gce-cloud-image container", func() {
				pvc, err := r.createPVC(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())

				pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
				Expect(err).ToNot(HaveOccurred())

				gceImage := findContainerInPod(pod, "build-gce-cloud-image")
				Expect(gceImage).ToNot(BeNil())
				Expect(gceImage.Resources.Limits.Memory().String()).To(Equal("256Mi"))
			})
		})

		When("spec.resources.netboot is set", func() {
			BeforeEach(func() {
				artifact.Spec.Image = buildv1alpha2.ImageSpec{Ref: testImageName}
				artifact.Spec.Artifacts = &buildv1alpha2.ArtifactSpec{Netboot: true}
				artifact.Spec.Resources.Netboot = &corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("250m"),
					},
					Limits: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("500m"),
					},
				}
			})

			It("applies netboot resources to the build-netboot container", func() {
				pvc, err := r.createPVC(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())

				pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
				Expect(err).ToNot(HaveOccurred())

				netboot := findContainerInPod(pod, "build-netboot")
				Expect(netboot).ToNot(BeNil())
				Expect(netboot.Resources.Requests.Cpu().String()).To(Equal("250m"))
				Expect(netboot.Resources.Limits.Cpu().String()).To(Equal("500m"))
			})
		})

		When("spec.resources.uki is set", func() {
			BeforeEach(func() {
				artifact.Spec.Image = buildv1alpha2.ImageSpec{Ref: testImageName}
				artifact.Spec.Artifacts = &buildv1alpha2.ArtifactSpec{
					UKI: &buildv1alpha2.UKISpec{
						ISO:        true,
						Container:  true,
						KeysVolume: ukiKeysVolumeName,
					},
				}
				artifact.Spec.Volumes = []corev1.Volume{
					{Name: ukiKeysVolumeName, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				}
				artifact.Spec.Resources.UKI = &corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("500m"),
					},
				}
			})

			It("applies uki resources to build-uki-* containers", func() {
				pvc, err := r.createPVC(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())

				pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
				Expect(err).ToNot(HaveOccurred())

				ukiISO := findContainerInPod(pod, "build-uki-iso")
				Expect(ukiISO).ToNot(BeNil())
				Expect(ukiISO.Resources.Requests.Cpu().String()).To(Equal("500m"))

				ukiContainer := findContainerInPod(pod, "build-uki-container")
				Expect(ukiContainer).ToNot(BeNil())
				Expect(ukiContainer.Resources.Requests.Cpu().String()).To(Equal("500m"))
			})
		})

		When("spec.resources.pod is set without specific kind", func() {
			BeforeEach(func() {
				artifact.Spec.Image = buildv1alpha2.ImageSpec{Ref: testImageName}
				artifact.Spec.Artifacts = &buildv1alpha2.ArtifactSpec{ISO: true}
				artifact.Spec.Resources.Pod = &corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("50m"),
					},
					Limits: corev1.ResourceList{
						corev1.ResourceMemory: resource.MustParse("128Mi"),
					},
				}
			})

			It("applies pod resources when no specific kind is set", func() {
				pvc, err := r.createPVC(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())

				pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
				Expect(err).ToNot(HaveOccurred())

				Expect(pod.Spec.Resources).ToNot(BeNil())
				Expect(pod.Spec.Resources.Requests.Cpu().String()).To(Equal("50m"))
				Expect(pod.Spec.Resources.Limits.Memory().String()).To(Equal("128Mi"))
			})
		})

		When("spec.resources is not set", func() {
			BeforeEach(func() {
				artifact.Spec.Image = buildv1alpha2.ImageSpec{Ref: testImageName}
				artifact.Spec.Artifacts = &buildv1alpha2.ArtifactSpec{ISO: true, CloudImage: true}
			})

			It("init containers have empty resource requirements when no resources are set", func() {
				pvc, err := r.createPVC(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())

				pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
				Expect(err).ToNot(HaveOccurred())
				Expect(pod.Spec.Resources).To(BeNil())

				cloudImage := findContainerInPod(pod, "build-cloud-image")
				Expect(cloudImage).ToNot(BeNil())
				Expect(cloudImage.Resources.Requests).To(BeZero())

				buildISO := findContainerInPod(pod, "build-iso")
				Expect(buildISO).ToNot(BeNil())
				Expect(buildISO.Resources.Requests).To(BeZero())
			})
		})

		When("spec.resources has both pod-level and per-kind resources", func() {
			BeforeEach(func() {
				artifact.Spec.Image = buildv1alpha2.ImageSpec{Ref: testImageName}
				artifact.Spec.Artifacts = &buildv1alpha2.ArtifactSpec{ISO: true, CloudImage: true}
				artifact.Spec.Resources = buildv1alpha2.ResourcesSpec{
					ISO: &corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("200m"),
						},
					},
					CloudImage: &corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("500m"),
						},
					},
					Pod: &corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("1"),
						},
					},
				}
			})

			It("applies per-kind resources to containers and pod-level to pod spec", func() {
				pvc, err := r.createPVC(context.TODO(), artifact)
				Expect(err).ToNot(HaveOccurred())

				pod, err := r.createBuilderPod(context.TODO(), artifact, pvc)
				Expect(err).ToNot(HaveOccurred())

				// build-iso should have ISO resources
				buildISO := findContainerInPod(pod, "build-iso")
				Expect(buildISO).ToNot(BeNil())
				Expect(buildISO.Resources.Requests.Cpu().String()).To(Equal("200m"))

				// build-cloud-image should have CloudImage resources
				cloudImage := findContainerInPod(pod, "build-cloud-image")
				Expect(cloudImage).ToNot(BeNil())
				Expect(cloudImage.Resources.Requests.Cpu().String()).To(Equal("500m"))

				// Pod-level resources should be set on the pod spec
				Expect(pod.Spec.Resources).ToNot(BeNil())
				Expect(pod.Spec.Resources.Requests.Cpu().String()).To(Equal("1"))
			})
		})
	})
})

var _ = Describe("checkExport", func() {
	const exportNamespace = "export-ns"

	var artifact *buildv1alpha2.OSArtifact

	// newExportingArtifact returns an artifact already in the Exporting phase,
	// with a single exporter that carries the given JobSpec.
	newExportingArtifact := func(exporter batchv1.JobSpec) *buildv1alpha2.OSArtifact {
		return &buildv1alpha2.OSArtifact{
			ObjectMeta: metav1.ObjectMeta{Name: "my-artifact", Namespace: exportNamespace},
			Spec: buildv1alpha2.OSArtifactSpec{
				Volumes: []corev1.Volume{{
					Name:         "artifacts",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
				}},
				Artifacts: &buildv1alpha2.ArtifactSpec{Volume: "artifacts"},
				Exporters: []batchv1.JobSpec{exporter},
			},
			Status: buildv1alpha2.OSArtifactStatus{Phase: buildv1alpha2.Exporting},
		}
	}

	// newExportJob returns the Job the reconciler would find for exporter 0.
	newExportJob := func(spec batchv1.JobSpec, status batchv1.JobStatus) *batchv1.Job {
		return &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "my-artifact-export-0",
				Namespace:   exportNamespace,
				Labels:      map[string]string{artifactLabel: "my-artifact"},
				Annotations: map[string]string{artifactExporterIndexAnnotation: "0"},
			},
			Spec:   spec,
			Status: status,
		}
	}

	// phaseAfterCheckExport runs checkExport against a fake client holding the
	// artifact and the job, and reports the phase it left behind.
	phaseAfterCheckExport := func(job *batchv1.Job) string {
		cl := fake.NewClientBuilder().
			WithScheme(clientgoscheme.Scheme).
			WithObjects(artifact, job).
			WithStatusSubresource(artifact).
			Build()
		r := &OSArtifactReconciler{Client: cl, Scheme: clientgoscheme.Scheme}

		_, err := r.checkExport(context.TODO(), artifact)
		Expect(err).ToNot(HaveOccurred())

		var updated buildv1alpha2.OSArtifact
		Expect(cl.Get(context.TODO(), client.ObjectKeyFromObject(artifact), &updated)).To(Succeed())
		return string(updated.Status.Phase)
	}

	Context("when the exporter asks for a single completion", func() {
		BeforeEach(func() {
			artifact = newExportingArtifact(batchv1.JobSpec{})
		})

		It("becomes Ready once the job has succeeded", func() {
			job := newExportJob(batchv1.JobSpec{}, batchv1.JobStatus{Succeeded: 1})
			Expect(phaseAfterCheckExport(job)).To(Equal(buildv1alpha2.Ready))
		})

		It("stays Exporting while the job is still running", func() {
			job := newExportJob(batchv1.JobSpec{}, batchv1.JobStatus{Active: 1})
			Expect(phaseAfterCheckExport(job)).To(Equal(buildv1alpha2.Exporting))
		})
	})

	Context("when the exporter asks for more than one completion", func() {
		// The reconciler defaults BackoffLimit to 0 on the Jobs it creates.
		exporter := batchv1.JobSpec{Completions: ptr(int32(2)), Parallelism: ptr(int32(2)), BackoffLimit: ptr(int32(0))}

		BeforeEach(func() {
			artifact = newExportingArtifact(exporter)
		})

		It("becomes Ready once every completion has succeeded", func() {
			job := newExportJob(exporter, batchv1.JobStatus{Succeeded: 2})
			Expect(phaseAfterCheckExport(job)).To(Equal(buildv1alpha2.Ready))
		})

		It("stays Exporting while only some completions have succeeded", func() {
			job := newExportJob(exporter, batchv1.JobStatus{Succeeded: 1, Active: 1})
			Expect(phaseAfterCheckExport(job)).To(Equal(buildv1alpha2.Exporting))
		})

		It("becomes Error when the job has failed", func() {
			job := newExportJob(exporter, batchv1.JobStatus{
				Failed: 2,
				Conditions: []batchv1.JobCondition{{
					Type:   batchv1.JobFailed,
					Status: corev1.ConditionTrue,
					Reason: "BackoffLimitExceeded",
				}},
			})
			Expect(phaseAfterCheckExport(job)).To(Equal(buildv1alpha2.Error))
		})

		It("does not panic when the job carries no backoff limit", func() {
			job := newExportJob(exporter, batchv1.JobStatus{Succeeded: 2})
			job.Spec.BackoffLimit = nil
			Expect(phaseAfterCheckExport(job)).To(Equal(buildv1alpha2.Ready))
		})
	})
})

var _ = Describe("OSArtifact spec.activeDeadlineSeconds", func() {
	newArtifact := func(deadline int64) *buildv1alpha2.OSArtifact {
		return &buildv1alpha2.OSArtifact{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("deadline-%d", time.Now().UnixNano()),
				Namespace: "default",
			},
			Spec: buildv1alpha2.OSArtifactSpec{
				Image:                 buildv1alpha2.ImageSpec{Ref: testImageName},
				Artifacts:             &buildv1alpha2.ArtifactSpec{},
				ActiveDeadlineSeconds: ptr(deadline),
			},
		}
	}

	DescribeTable("is accepted by the API server",
		func(deadline int64) {
			artifact := newArtifact(deadline)
			Expect(k8sClient.Create(context.Background(), artifact)).To(Succeed())
			Expect(k8sClient.Delete(context.Background(), artifact)).To(Succeed())
		},
		Entry("1", int64(1)),
		Entry("the largest value a Pod accepts", int64(2147483647)),
	)

	It("is rejected by the API server above what a Pod accepts", func() {
		artifact := newArtifact(2147483648)
		err := k8sClient.Create(context.Background(), artifact)
		if err == nil {
			_ = k8sClient.Delete(context.Background(), artifact)
		}
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected an Invalid error, got %v", err)
		Expect(err.Error()).To(ContainSubstring("spec.activeDeadlineSeconds"))
	})
})
