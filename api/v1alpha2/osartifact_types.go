/*
Copyright 2022.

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

package v1alpha2

import (
	"errors"
	"fmt"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type OSArtifactKind string

const (
	OSArtifactKindISO            OSArtifactKind = "iso"
	OSArtifactKindCloud          OSArtifactKind = "cloud"
	OSArtifactKindAzure          OSArtifactKind = "azure"
	OSArtifactKindGCE            OSArtifactKind = "gce"
	OSArtifactKindNetboot        OSArtifactKind = "netboot"
	OSArtifactKindUKI            OSArtifactKind = "uki"
	OSArtifactKindBuildah        OSArtifactKind = "buildah"
	OSArtifactKindImageExtractor OSArtifactKind = "imageExtractor"
)

var reservedVolumeNames = map[string]bool{
	"artifacts":   true,
	"rootfs":      true,
	"config":      true,
	"ocispec":     true,
	"cloudconfig": true,
}

// BuildImage specifies the registry, repository, and tag of the built image. Used when building (Ref empty); makes it easy for tools like updatecli or renovate to bump only the tag.
type BuildImage struct {
	// Registry is the image registry (e.g. myregistry.com).
	Registry string `json:"registry"`

	// Repository is the image repository and path (e.g. my-ns/myimage).
	Repository string `json:"repository"`

	// Tag is the image tag (e.g. v3.6.0).
	Tag string `json:"tag"`
}

// ImageRef returns the full image reference (registry/repository:tag).
func (b *BuildImage) ImageRef() string {
	if b == nil {
		return ""
	}
	return b.Registry + "/" + b.Repository + ":" + b.Tag
}

// ImageSpec describes how to obtain the Stage 1 OCI image (pre-built or built from a definition).
//
// When Ref is set, the image is pre-built (no build). BuildOptions and OCISpec are ignored.
//
// When Ref is empty, we build the image. At least one of BuildOptions or OCISpec must be set; both may be set.
// The final build definition is constructed as follows:
//   - OCISpec only: the user's OCI spec (from Ref) is the full definition and must include the base image (FROM) and any kairos-init logic ("advanced" mode).
//   - BuildOptions only: the operator constructs the definition from BuildOptions (injects FROM baseImage, then default kairos-init flow).
//   - OCISpec + BuildOptions: the operator injects "FROM buildOptions.baseImage" at the top, then the user's spec (dashboard + user parts), then the kairos-init block at the bottom. BuildOptions fields populate args passed to kairos-init. The user/dashboard parts must not add their own FROM when both are set.
type ImageSpec struct {
	// Ref is a pre-built Kairos image reference (no build). When set, BuildOptions and OCISpec are ignored.
	Ref string `json:"ref,omitempty"`

	// BuildOptions: when used alone, the operator builds from its default OCI build definition (version and baseImage required); baseImage is used as the injected FROM.
	// When used with OCISpec, the operator injects FROM baseImage at the top, then the user's spec, then the kairos-init block at the bottom; BuildOptions supply args for kairos-init.
	// +optional
	BuildOptions *BuildOptions `json:"buildOptions,omitempty"`

	// OCISpec is a user-supplied OCI build definition (with optional templating). When used alone, it must be the full definition.
	// When used with BuildOptions, the operator injects FROM baseImage at the top, then the user's spec, then kairos-init at the bottom. Ref is required when OCISpec is used to build.
	// +optional
	OCISpec *OCISpec `json:"ociSpec,omitempty"`

	// BuildImage is the registry, repository, and tag of the built image. Only used when building (Ref empty); when set, Ref must be empty. When empty, the built image name defaults to the OSArtifact resource name. Splitting into registry/repository/tag makes it easier for tools like updatecli or renovate to bump only the tag.
	// +optional
	BuildImage *BuildImage `json:"buildImage,omitempty"`

	// Push, when true, pushes the built image to a registry. Only used when building; ignored when Ref is set.
	// +optional
	Push bool `json:"push,omitempty"`

	// ImageCredentialsSecretRef references a Secret with registry auth for pull and push (e.g. .dockerconfigjson). Used when pulling image.ref, when building (the OCI build container pulls the base image), and when pushing the built image. When key is empty, the whole Secret is used.
	// +optional
	ImageCredentialsSecretRef *SecretKeySelector `json:"imageCredentialsSecretRef,omitempty"`

	// BuildEnv are environment variables for the container that fetches the image: the OCI build container when building (Ref empty), or the container that pulls image.ref. Use for proxy settings (e.g. HTTP_PROXY, HTTPS_PROXY, NO_PROXY) or any other build-time env.
	// +optional
	BuildEnv []corev1.EnvVar `json:"buildEnv,omitempty"`

	// CACertificatesVolume names a volume (from spec.volumes) to mount at /etc/ssl/buildah/certs. Use for custom CA certificates when pulling or pushing images (e.g. private registries). When building (Ref empty) it is passed to buildah as --cert-dir. When pulling image.ref it is added to SSL_CERT_DIR next to /etc/ssl/certs, so the certificates are trusted on top of the system ones; an SSL_CERT_DIR set in BuildEnv takes precedence.
	// +optional
	CACertificatesVolume string `json:"caCertificatesVolume,omitempty"`

	// StorageVolume names a volume (from spec.volumes) to mount at /var/lib/containers for Buildah's image storage. Only used when building (Ref empty). When empty, Buildah uses the container's writable layer. The volume is always mounted with subPath "containers".
	// +optional
	StorageVolume string `json:"storageVolume,omitempty"`

	// PullInsecureRegistry allows pulling images from registries over plain HTTP or with untrusted/self-signed TLS certificates. It applies wherever the operator pulls an image: the buildah base-image pull during the OCI build step (buildah bud --tls-verify=false), and the auroraboot unpack of a pre-built image.ref and of artifacts.bundles (auroraboot unpack --allow-insecure-registries). Use for HTTP-only or self-signed-cert registries, for example a local or in-cluster registry.
	// +optional
	PullInsecureRegistry bool `json:"pullInsecureRegistry,omitempty"`

	// PushInsecureRegistry disables TLS verification when pushing the built image to the registry (buildah push --tls-verify=false). Use for HTTP-only or self-signed-cert destination registries. Only used when Push is true.
	// +optional
	PushInsecureRegistry bool `json:"pushInsecureRegistry,omitempty"`
}

// BuildOptions holds options for building with the default OCI build definition (Stage 1).
// Maps to build definition ARGs and is passed as --build-arg to the OCI build step.
type BuildOptions struct {
	// Version is the Kairos version (e.g. v3.6.0). Required when using buildOptions.
	Version string `json:"version"`

	// BaseImage is the base image for the OCI build (e.g. ubuntu:24.04). When BuildOptions is set, the operator injects "FROM BaseImage" at the top of the final Dockerfile (BuildOptions-only or OCISpec+BuildOptions). Required when using buildOptions.
	// +required
	// +kubebuilder:validation:MinLength=1
	BaseImage string `json:"baseImage,omitempty"`

	// Model is the Kairos model (e.g. generic).
	Model string `json:"model,omitempty"`

	// TrustedBoot enables trusted boot (UKI). Phase 2.
	TrustedBoot bool `json:"trustedBoot,omitempty"`

	// KubernetesDistro is the Kubernetes distribution (e.g. k3s, k0s).
	KubernetesDistro string `json:"kubernetesDistro,omitempty"`

	// KubernetesVersion is the Kubernetes version (e.g. v1.28.0).
	KubernetesVersion string `json:"kubernetesVersion,omitempty"`

	// FIPS enables FIPS mode.
	FIPS bool `json:"fips,omitempty"`

	// KairosInitImage overrides the container image used for the kairos-init
	// build stage. When empty, the built-in default is used
	// (quay.io/kairos/kairos-init:<default-tag>). Setting this lets an
	// operator pin the exact kairos-init image tag or replace the ref
	// entirely (for example, an air-gapped mirror).
	// +optional
	KairosInitImage string `json:"kairosInitImage,omitempty"`
}

// OCISpec describes building with a custom OCI build definition (Stage 1).
type OCISpec struct {
	// Ref points to a Secret that contains the OCI build definition (e.g. a Dockerfile-format file).
	Ref *SecretKeySelector `json:"ref,omitempty"`

	// TemplateValuesFrom references a Secret whose data entries are used as template values when rendering the build definition.
	// Only Secrets are supported; ConfigMaps are not. When key is empty, all Secret data keys are used.
	// +optional
	TemplateValuesFrom *SecretKeySelector `json:"templateValuesFrom,omitempty"`

	// TemplateValues are inline template values for rendering the build definition. Takes precedence over TemplateValuesFrom on key conflict.
	// +optional
	TemplateValues map[string]string `json:"templateValues,omitempty"`

	// BuildContextVolume names a volume (from spec.volumes) to mount as the OCI build context at /workspace for the OCI build step.
	// +optional
	BuildContextVolume string `json:"buildContextVolume,omitempty"`
}

// ArtifactSpec describes which artifacts to produce from the Stage 1 image (Stage 2) and related options.
//
// +kubebuilder:validation:XValidation:rule="!has(self.disk) || !has(self.disk.bootActive) || !self.disk.bootActive || (has(self.cloudImage) && self.cloudImage) || (has(self.azureImage) && self.azureImage) || (has(self.gceImage) && self.gceImage)",message="disk.bootActive requires at least one of cloudImage, azureImage or gceImage"
type ArtifactSpec struct {
	// +kubebuilder:validation:Enum=amd64;arm64
	Arch string `json:"arch,omitempty"`

	ISO        bool   `json:"iso,omitempty"`
	DiskSize   string `json:"diskSize,omitempty"`
	CloudImage bool   `json:"cloudImage,omitempty"`
	AzureImage bool   `json:"azureImage,omitempty"`
	GCEImage   bool   `json:"gceImage,omitempty"`

	// Disk sets the raw disk layout of cloudImage, azureImage and gceImage.
	// +optional
	Disk *DiskOptions `json:"disk,omitempty"`

	Netboot bool `json:"netboot,omitempty"`
	// NetbootURL is ignored. auroraboot netboot only extracts the kernel,
	// initrd and squashfs from the ISO; it does not use a base URL.
	//
	// Deprecated: has no effect and will be removed in a future API version.
	// +optional
	NetbootURL string `json:"netbootURL,omitempty"`

	CloudConfigRef *SecretKeySelector `json:"cloudConfigRef,omitempty"`
	GRUBConfig     string             `json:"grubConfig,omitempty"`

	Bundles       []string `json:"bundles,omitempty"`
	OSRelease     string   `json:"osRelease,omitempty"`
	KairosRelease string   `json:"kairosRelease,omitempty"`

	// OverlayISOVolume names a volume (from spec.volumes) for --overlay-iso (auroraboot build-iso).
	// +optional
	OverlayISOVolume string `json:"overlayISOVolume,omitempty"`

	// OverlayRootfsVolume names a volume (from spec.volumes) for --overlay-rootfs (auroraboot build-iso).
	// +optional
	OverlayRootfsVolume string `json:"overlayRootfsVolume,omitempty"`

	// UKI specifies signed (UKI) artifact outputs and the volume holding signing keys.
	// When any of iso, container, or efi is true, keysVolume is required and must reference spec.volumes.
	// +optional
	UKI *UKISpec `json:"uki,omitempty"`

	// Volume names a volume (from spec.volumes) to use for build outputs (ISO, cloud images, etc.) instead of the operator-created PVC. When set, the operator does not create a PVC; the builder pod and exporter jobs use this volume (mounted at /artifacts). It must differ from RootfsVolume and, when building, image.storageVolume. When empty, the operator creates a PVC. Useful for mounting a host directory (e.g. hostPath) so artifacts land directly on the node. Only relevant when at least one artifact type is enabled.
	// +optional
	Volume string `json:"volume,omitempty"`

	// RootfsVolume names a volume (from spec.volumes) to use for the unpacked root filesystem. When empty, the builder Pod uses an emptyDir volume. The volume is always mounted with subPath "rootfs".
	// +optional
	RootfsVolume string `json:"rootfsVolume,omitempty"`
}

// DiskOptions sets the raw disk layout options, passed to auroraboot as the matching disk.* keys. Requires auroraboot v0.29.0 or newer.
//
// +kubebuilder:validation:XValidation:rule="!has(self.stateSlots) || (has(self.bootActive) && self.bootActive)",message="stateSlots requires bootActive"
// +kubebuilder:validation:XValidation:rule="!has(self.noRecovery) || !self.noRecovery || (has(self.bootActive) && self.bootActive)",message="noRecovery requires bootActive"
// +kubebuilder:validation:XValidation:rule="!has(self.noRecovery) || !self.noRecovery || (has(self.stateSlots) && self.stateSlots == 1)",message="noRecovery requires stateSlots to be 1, because one slot leaves no room for the upgrade transition image"
type DiskOptions struct {
	// BootActive builds COS_STATE at build time, so the image boots straight into the active system instead of booting into recovery and resetting on first boot (auroraboot disk.boot_active).
	// +optional
	BootActive bool `json:"bootActive,omitempty"`

	// StateSlots sizes COS_STATE for 1, 2 or 3 system images (auroraboot disk.state_slots). With 1 the node cannot be upgraded in place. When empty, auroraboot uses 3. Requires bootActive.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=3
	// +optional
	StateSlots int `json:"stateSlots,omitempty"`

	// NoRecovery skips the COS_RECOVERY partition, so the node cannot be reset or upgraded in place (auroraboot disk.no_recovery). Meant for nodes that are replaced instead of upgraded, for example Cluster API machines. Requires bootActive and stateSlots set to 1.
	// +optional
	NoRecovery bool `json:"noRecovery,omitempty"`
}

// UKISpec groups UKI (signed/trusted boot) artifact options. Keys are read from the volume named by KeysVolume.
//
// +kubebuilder:validation:XValidation:rule="!( (self.iso || self.container || self.efi) && (!has(self.keysVolume) || self.keysVolume == \"\") )",message="keysVolume is required when at least one of iso, container, or efi is true"
type UKISpec struct {
	// ISO requests a signed UKI ISO (auroraboot build-uki --output-type iso).
	// +optional
	ISO bool `json:"iso,omitempty"`

	// Container requests a signed UKI OCI image (auroraboot build-uki --output-type container).
	// +optional
	Container bool `json:"container,omitempty"`

	// EFI requests a raw directory of signed .efi files (auroraboot build-uki --output-type uki).
	// +optional
	EFI bool `json:"efi,omitempty"`

	// KeysVolume names a volume (from spec.volumes) that holds signing keys (PK.auth, KEK.auth, db.auth, db.key, db.pem, tpm2-pcr-private.pem). Required whenever the uki block is used (all UKI outputs need signing keys).
	KeysVolume string `json:"keysVolume"`
}

// OSArtifactSpec defines the desired state of OSArtifact
type OSArtifactSpec struct {
	// Image describes how to obtain the Stage 1 OCI image. Required.
	// When image.ref is set, the image is pre-built. When empty, at least one of image.buildOptions or image.ociSpec must be set (both allowed; when both are set, operator injects FROM + kairos-init).
	Image ImageSpec `json:"image"`

	// Artifacts describes which artifacts to produce from the Stage 1 image (Stage 2).
	// When nil or no artifact type enabled, only Stage 1 runs (OCI build + optional push).
	// +optional
	Artifacts *ArtifactSpec `json:"artifacts,omitempty"`

	ImagePullSecrets []corev1.LocalObjectReference     `json:"imagePullSecrets,omitempty"`
	Exporters        []batchv1.JobSpec                 `json:"exporters,omitempty"`
	Volume           *corev1.PersistentVolumeClaimSpec `json:"volume,omitempty"`

	// NodeSelector constrains the builder Pod to nodes matching all the specified labels.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// Tolerations allow the builder Pod to be scheduled onto nodes with matching taints.
	// +optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// Affinity constrains the builder Pod using node/pod affinity rules.
	// +optional
	Affinity *corev1.Affinity `json:"affinity,omitempty"`

	// PodLabels are additional labels to set on the builder Pod metadata.
	// +optional
	PodLabels map[string]string `json:"podLabels,omitempty"`

	// PodAnnotations are additional annotations to set on the builder Pod metadata.
	// +optional
	PodAnnotations map[string]string `json:"podAnnotations,omitempty"`

	// Resources defines resource requests and limits for builder pods.
	// +optional
	Resources ResourcesSpec `json:"resources,omitempty"`

	// ActiveDeadlineSeconds limits how long the builder Pod may run, counted from when the
	// kubelet starts it. When it runs out, the Pod is stopped and the OSArtifact moves to
	// the Error phase. Exporters are not covered: set activeDeadlineSeconds on their JobSpec.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=2147483647
	// +optional
	ActiveDeadlineSeconds *int64 `json:"activeDeadlineSeconds,omitempty"`

	// Volumes defines additional volumes available to importers and the build pod.
	// Volume names must not collide with internal names: "artifacts", "rootfs", "config", "ocispec", "cloudconfig".
	// +optional
	Volumes []corev1.Volume `json:"volumes,omitempty"`

	// Importers are init containers that run before the build phase on the builder Pod.
	// +optional
	Importers []corev1.Container `json:"importers,omitempty"`

	// NameOverride allows to override the artifact name. Default to metadata.name
	// +optional
	NameOverride NameOverrideSpec `json:"nameOverride,omitempty"`
}

type NameOverrideSpec struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +optional
	ISO string `json:"iso,omitempty"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +optional
	CloudImage string `json:"cloudImage,omitempty"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +optional
	AzureImage string `json:"azureImage,omitempty"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +optional
	GCEImage string `json:"gceImage,omitempty"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +optional
	Netboot string `json:"netboot,omitempty"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +optional
	UKI string `json:"uki,omitempty"`
}

// ResourcesSpec defines resource requests and limits per artifact kind.
type ResourcesSpec struct {
	// ISO resource requirements for the ISO builder container.
	// +optional
	ISO *corev1.ResourceRequirements `json:"iso,omitempty"`

	// CloudImage resource requirements for the cloud image builder container.
	// +optional
	CloudImage *corev1.ResourceRequirements `json:"cloudImage,omitempty"`

	// AzureImage resource requirements for the Azure image builder container.
	// +optional
	AzureImage *corev1.ResourceRequirements `json:"azureImage,omitempty"`

	// GCEImage resource requirements for the GCE image builder container.
	// +optional
	GCEImage *corev1.ResourceRequirements `json:"gceImage,omitempty"`

	// Netboot resource requirements for the netboot container.
	// +optional
	Netboot *corev1.ResourceRequirements `json:"netboot,omitempty"`

	// UKI resource requirements for the UKI (signed boot) builder containers.
	// +optional
	UKI *corev1.ResourceRequirements `json:"uki,omitempty"`

	// Buildah resource requirements for the buildah-build container.
	// +optional
	Buildah *corev1.ResourceRequirements `json:"buildah,omitempty"`

	// ImageExtractor resource requirements for the image-extractor container.
	// +optional
	ImageExtractor *corev1.ResourceRequirements `json:"imageExtractor,omitempty"`

	// Pod sets pod-level resource requests and limits on the builder pod. Requires
	// the PodLevelResources feature gate on the cluster (beta since Kubernetes 1.32);
	// on clusters without it, this field is silently dropped by the API server.
	// When set alongside per-kind resources above, Kubernetes validates that pod-level
	// values are at least the effective sum of container-level values.
	// +optional
	Pod *corev1.ResourceRequirements `json:"pod,omitempty"`
}

type SecretKeySelector struct {
	Name string `json:"name"`
	// +optional
	Key string `json:"key,omitempty"`
}

type ArtifactPhase string

const (
	Pending   = "Pending"
	Building  = "Building"
	Exporting = "Exporting"
	Ready     = "Ready"
	Error     = "Error"
)

// OSArtifactStatus defines the observed state of OSArtifact
type OSArtifactStatus struct {
	// +kubebuilder:default=Pending
	Phase ArtifactPhase `json:"phase,omitempty"`
	// Message reports success or failure details (e.g. export job failure reason).
	// +optional
	Message string `json:"message,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`,description="Age"

// OSArtifact is the Schema for the osartifacts API
type OSArtifact struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   OSArtifactSpec   `json:"spec,omitempty"`
	Status OSArtifactStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// OSArtifactList contains a list of OSArtifact
type OSArtifactList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []OSArtifact `json:"items"`
}

func (s *OSArtifactSpec) ArchSanitized() (string, error) {
	arch := ""
	if s.Artifacts != nil {
		arch = s.Artifacts.Arch
	}
	if arch != "amd64" && arch != "arm64" && arch != "" {
		return "", errors.New("arch must be either 'amd64', 'arm64', or empty")
	}
	return arch, nil
}

// Validate checks that the OSArtifactSpec is internally consistent:
// - spec.image is required; when ref empty, at least one of buildOptions or ociSpec; volume refs must exist in spec.volumes
// - spec.artifacts overlay volume refs must exist in spec.volumes
func (s *OSArtifactSpec) Validate() error {
	volumeNames := make(map[string]bool, len(s.Volumes))
	for i, v := range s.Volumes {
		if v.Name == "" {
			return fmt.Errorf("spec.volumes[%d].name must not be empty", i)
		}
		if reservedVolumeNames[v.Name] {
			return fmt.Errorf("volume name %q is reserved for internal use", v.Name)
		}
		if volumeNames[v.Name] {
			return fmt.Errorf("duplicate volume name %q in spec.volumes", v.Name)
		}
		volumeNames[v.Name] = true
	}

	if err := validateImageSpec(&s.Image, volumeNames); err != nil {
		return err
	}
	// When using a pre-built image (image.ref), artifacts are required; otherwise the OSArtifact would be a no-op.
	if s.Image.Ref != "" && s.Artifacts == nil {
		return fmt.Errorf("spec.artifacts is required when spec.image.ref is set (pre-built image); specify which artifacts to produce (e.g. ISO, cloud image)")
	}
	if s.Artifacts != nil {
		if err := s.validateArtifactSpec(volumeNames); err != nil {
			return err
		}
	}

	return nil
}

func validateImageSpec(img *ImageSpec, volumeNames map[string]bool) error {
	hasRef := img.Ref != ""
	hasBuildOptions := img.BuildOptions != nil
	hasOCISpec := img.OCISpec != nil && img.OCISpec.Ref != nil

	// BuildImage is only used when building; mutually exclusive with Ref.
	if img.BuildImage != nil && img.BuildImage.ImageRef() != "" && hasRef {
		return fmt.Errorf("spec.image.buildImage is only used when building; ref must be empty when buildImage is set")
	}
	if img.BuildImage != nil && (img.BuildImage.Registry != "" || img.BuildImage.Repository != "" || img.BuildImage.Tag != "") {
		if img.BuildImage.Registry == "" || img.BuildImage.Repository == "" || img.BuildImage.Tag == "" {
			return fmt.Errorf("spec.image.buildImage: when set, registry, repository, and tag are all required")
		}
	}

	if img.CACertificatesVolume != "" {
		if !volumeNames[img.CACertificatesVolume] {
			return fmt.Errorf("spec.image.caCertificatesVolume references volume %q which is not defined in spec.volumes", img.CACertificatesVolume)
		}
	}

	if hasRef {
		// Pre-built image; no build. BuildOptions and OCISpec are ignored.
		return nil
	}

	// Building: at least one of BuildOptions or OCISpec must be set.
	if !hasBuildOptions && !hasOCISpec {
		return fmt.Errorf("spec.image: when ref is empty, at least one of buildOptions or ociSpec must be set")
	}

	// When pushing, buildImage (registry, repository, tag) is required so we have a valid destination.
	if img.Push {
		if img.BuildImage == nil || img.BuildImage.Registry == "" || img.BuildImage.Repository == "" || img.BuildImage.Tag == "" {
			return fmt.Errorf("spec.image.push is true but buildImage is missing or incomplete; when pushing, registry, repository, and tag are required")
		}
	}

	if hasBuildOptions {
		if img.BuildOptions.Version == "" {
			return fmt.Errorf("spec.image.buildOptions.version is required when using buildOptions")
		}
		if img.BuildOptions.BaseImage == "" {
			return fmt.Errorf("spec.image.buildOptions.baseImage is required when using buildOptions")
		}
	}
	// Checked whenever ociSpec is set: with buildOptions the controller fills in ref itself, but still mounts this volume.
	if img.OCISpec != nil && img.OCISpec.BuildContextVolume != "" {
		if !volumeNames[img.OCISpec.BuildContextVolume] {
			return fmt.Errorf("spec.image.ociSpec.buildContextVolume references volume %q which is not defined in spec.volumes", img.OCISpec.BuildContextVolume)
		}
	}
	if img.StorageVolume != "" && !volumeNames[img.StorageVolume] {
		return fmt.Errorf("spec.image.storageVolume references volume %q which is not defined in spec.volumes", img.StorageVolume)
	}

	return nil
}

func (s *OSArtifactSpec) validateArtifactSpec(volumeNames map[string]bool) error {
	a := s.Artifacts
	hasStandard := a.ISO || a.CloudImage || a.AzureImage || a.GCEImage || a.Netboot
	hasUKI := a.UKI != nil && (a.UKI.ISO || a.UKI.Container || a.UKI.EFI)
	if !hasStandard && !hasUKI {
		return fmt.Errorf("spec.artifacts: at least one artifact type must be enabled (iso, cloudImage, azureImage, gceImage, netboot, or uki.iso/uki.container/uki.efi)")
	}

	if err := validateArtifactVolumeRefs(a, volumeNames); err != nil {
		return err
	}

	if err := validateCloudConfigRef(a.CloudConfigRef); err != nil {
		return err
	}

	if err := validateArtifactAliasing(s, a); err != nil {
		return err
	}

	if hasUKI {
		if a.UKI.KeysVolume == "" {
			return fmt.Errorf("spec.artifacts.uki.keysVolume is required when any of uki.iso, uki.container, or uki.efi is true")
		}
		if !volumeNames[a.UKI.KeysVolume] {
			return fmt.Errorf("spec.artifacts.uki.keysVolume references volume %q which is not defined in spec.volumes", a.UKI.KeysVolume)
		}
	}
	if a.UKI != nil && a.UKI.ISO && (a.ISO || a.Netboot) &&
		s.NameOverride.UKI != "" && s.NameOverride.UKI == s.NameOverride.ISO {
		return fmt.Errorf("spec.nameOverride.uki %q must differ from spec.nameOverride.iso when both uki.iso and iso/netboot are enabled: both artifacts would be written to /artifacts/%s.iso", s.NameOverride.UKI, s.NameOverride.UKI)
	}
	return nil
}

func validateArtifactVolumeRefs(a *ArtifactSpec, volumeNames map[string]bool) error {
	for _, ref := range []struct{ name, field string }{
		{a.OverlayISOVolume, "spec.artifacts.overlayISOVolume"},
		{a.OverlayRootfsVolume, "spec.artifacts.overlayRootfsVolume"},
		{a.Volume, "spec.artifacts.volume"},
		{a.RootfsVolume, "spec.artifacts.rootfsVolume"},
	} {
		if ref.name != "" && !volumeNames[ref.name] {
			return fmt.Errorf("%s references volume %q which is not defined in spec.volumes", ref.field, ref.name)
		}
	}
	return nil
}

// validateCloudConfigRef requires both fields of cloudConfigRef. The Secret is
// mounted with subPath set to the key, so an empty key mounts the whole Secret
// as a directory and the build fails late with an unrelated AuroraBoot error.
func validateCloudConfigRef(ref *SecretKeySelector) error {
	if ref == nil {
		return nil
	}
	if ref.Name == "" {
		return fmt.Errorf("spec.artifacts.cloudConfigRef.name is required")
	}
	if ref.Key == "" {
		return fmt.Errorf("spec.artifacts.cloudConfigRef.key is required: name the key of Secret %q that holds the cloud config", ref.Name)
	}
	return nil
}

func validateArtifactAliasing(s *OSArtifactSpec, a *ArtifactSpec) error {
	if a.Volume != "" && a.Volume == a.RootfsVolume {
		return fmt.Errorf("spec.artifacts.volume %q must differ from spec.artifacts.rootfsVolume", a.Volume)
	}
	if s.Image.Ref == "" && a.Volume != "" && a.Volume == s.Image.StorageVolume {
		return fmt.Errorf("spec.artifacts.volume %q must differ from spec.image.storageVolume", a.Volume)
	}
	return nil
}

// Validate runs OSArtifactSpec.Validate plus the checks that depend on
// metadata.name, such as the resolved output file names.
func (s *OSArtifact) Validate() error {
	if err := s.Spec.Validate(); err != nil {
		return err
	}
	return s.validateISONames()
}

// validateISONames rejects specs where build-uki and build-iso would write the
// same /artifacts/<name>.iso. build-iso runs after build-uki and replaces the
// file, so the signed ISO would be lost.
func (s *OSArtifact) validateISONames() error {
	a := s.Spec.Artifacts
	if a == nil || a.UKI == nil || !a.UKI.ISO || (!a.ISO && !a.Netboot) {
		return nil
	}
	uki := s.UKIArtifactName()
	iso := s.ArtifactNameFor(OSArtifactKindISO)
	if uki != iso {
		return nil
	}
	return fmt.Errorf("the UKI ISO and the unsigned ISO would both be written to /artifacts/%s.iso "+
		"(UKI name from spec.nameOverride.uki %q, unsigned ISO name from spec.nameOverride.iso %q, metadata.name %q); "+
		"set spec.nameOverride.uki or spec.nameOverride.iso so they differ",
		iso, s.Spec.NameOverride.UKI, s.Spec.NameOverride.ISO, s.Name)
}

// UKIArtifactName returns the basename build-uki writes its outputs under.
// Without spec.nameOverride.uki it is <metadata.name>-uki, so it does not
// collide with the unsigned <metadata.name>.iso.
func (s *OSArtifact) UKIArtifactName() string {
	if s.Spec.NameOverride.UKI != "" {
		return s.Spec.NameOverride.UKI
	}
	return s.Name + "-uki"
}

func (s *OSArtifact) ArtifactNameFor(kind OSArtifactKind) string {
	switch kind {
	case OSArtifactKindISO:
		if s.Spec.NameOverride.ISO != "" {
			return s.Spec.NameOverride.ISO
		}
	case OSArtifactKindCloud:
		if s.Spec.NameOverride.CloudImage != "" {
			return s.Spec.NameOverride.CloudImage
		}
	case OSArtifactKindAzure:
		if s.Spec.NameOverride.AzureImage != "" {
			return s.Spec.NameOverride.AzureImage
		}
	case OSArtifactKindGCE:
		if s.Spec.NameOverride.GCEImage != "" {
			return s.Spec.NameOverride.GCEImage
		}
	case OSArtifactKindNetboot:
		if s.Spec.NameOverride.Netboot != "" {
			return s.Spec.NameOverride.Netboot
		}
	case OSArtifactKindUKI:
		if s.Spec.NameOverride.UKI != "" {
			return s.Spec.NameOverride.UKI
		}
	}
	return s.Name
}

func (s *OSArtifact) ResourcesFor(kind OSArtifactKind) corev1.ResourceRequirements {
	var resources *corev1.ResourceRequirements

	switch kind {
	case OSArtifactKindISO:
		resources = s.Spec.Resources.ISO
	case OSArtifactKindCloud:
		resources = s.Spec.Resources.CloudImage
	case OSArtifactKindAzure:
		resources = s.Spec.Resources.AzureImage
	case OSArtifactKindGCE:
		resources = s.Spec.Resources.GCEImage
	case OSArtifactKindNetboot:
		resources = s.Spec.Resources.Netboot
	case OSArtifactKindUKI:
		resources = s.Spec.Resources.UKI
	case OSArtifactKindBuildah:
		resources = s.Spec.Resources.Buildah
	case OSArtifactKindImageExtractor:
		resources = s.Spec.Resources.ImageExtractor
	}

	if resources == nil {
		return corev1.ResourceRequirements{}
	}

	return *resources
}
