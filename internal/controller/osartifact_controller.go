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

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"

	buildv1alpha2 "github.com/kairos-io/kairos-operator/api/v1alpha2"
	"github.com/kairos-io/kairos-operator/internal/utils"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	FinalizerName                   = "build.kairos.io/osbuilder-finalizer"
	CompatibleAurorabootVersion     = "v0.29.0"
	CompatibleBuildahVersion        = "v1.43.1"
	artifactLabel                   = "build.kairos.io/artifact"
	osArtifactKind                  = "OSArtifact"
	artifactExporterIndexAnnotation = "build.kairos.io/export-index"
	// OCISpecSecretKey is the Secret data key for the OCI build definition.
	OCISpecSecretKey = "ociSpec"
	// invalidSpecMessagePrefix starts status.message when spec validation rejected the OSArtifact.
	invalidSpecMessagePrefix = "invalid OSArtifact spec: "
)

// artifactLabelValue returns the value artifactLabel carries on every child object.
// An OSArtifact name is a DNS subdomain and may be up to 253 characters, while a label
// value stops at 63, so a longer name goes through the same truncation the child object
// names use. A name that already fits is returned untouched: TruncateNameWithHash starts
// hashing above 50 characters, and children an older operator labelled with a 51 to 63
// character name would no longer match the selectors. Children are mapped back to their
// OSArtifact through the owner reference, never by reading this value back as a name.
func artifactLabelValue(artifact *buildv1alpha2.OSArtifact) string {
	if len(artifact.Name) <= utils.KubernetesNameLengthLimit {
		return artifact.Name
	}

	return utils.TruncateNameWithHash(artifact.Name, utils.KubernetesNameLengthLimit)
}

// OSArtifactReconciler reconciles a OSArtifact object
type OSArtifactReconciler struct {
	client.Client
	Scheme       *runtime.Scheme
	ServingImage string
	ToolImage    string
	BuildahImage string
	CopierImage  string
}

// +kubebuilder:rbac:groups=build.kairos.io,resources=osartifacts,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=build.kairos.io,resources=osartifacts/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=build.kairos.io,resources=osartifacts/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;create;delete;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;delete

func (r *OSArtifactReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	var artifact buildv1alpha2.OSArtifact
	if err := r.Get(ctx, req.NamespacedName, &artifact); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	if artifact.DeletionTimestamp != nil {
		if controllerutil.ContainsFinalizer(&artifact, FinalizerName) {
			controllerutil.RemoveFinalizer(&artifact, FinalizerName)
			return ctrl.Result{}, r.Update(ctx, &artifact)
		}
		return ctrl.Result{}, nil
	}

	// Skip reconciliation if the namespace is terminating; creating ConfigMaps etc. would be forbidden.
	var ns corev1.Namespace
	if err := r.Get(ctx, types.NamespacedName{Name: artifact.Namespace}, &ns); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	if ns.DeletionTimestamp != nil {
		return ctrl.Result{}, nil
	}

	if !controllerutil.ContainsFinalizer(&artifact, FinalizerName) {
		controllerutil.AddFinalizer(&artifact, FinalizerName)
		if err := r.Update(ctx, &artifact); err != nil {
			return ctrl.Result{}, err
		}
	}

	logger.Info(fmt.Sprintf("Reconciling %s/%s", artifact.Namespace, artifact.Name))

	switch artifact.Status.Phase {
	case buildv1alpha2.Exporting:
		return r.checkExport(ctx, &artifact)
	case buildv1alpha2.Error:
		// A spec rejected by validation is checked again on every change, so
		// fixing the spec starts the build. Other errors stay final.
		if strings.HasPrefix(artifact.Status.Message, invalidSpecMessagePrefix) {
			return r.checkBuild(ctx, &artifact)
		}
		return ctrl.Result{}, nil
	case buildv1alpha2.Ready:
		return ctrl.Result{}, nil
	default:
		return r.checkBuild(ctx, &artifact)
	}
}

// CreateConfigMap generates a configmap required for building a custom image
func (r *OSArtifactReconciler) CreateConfigMap(ctx context.Context, artifact *buildv1alpha2.OSArtifact) error {
	cm := r.genConfigMap(artifact)
	if cm.Labels == nil {
		cm.Labels = map[string]string{}
	}
	cm.Labels[artifactLabel] = artifactLabelValue(artifact)
	if err := controllerutil.SetOwnerReference(artifact, cm, r.Scheme); err != nil {
		return err
	}
	if err := r.Create(ctx, cm); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return err
		}
		existing := &corev1.ConfigMap{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(cm), existing); err != nil {
			return err
		}
		if !ownedByArtifact(existing, artifact) {
			return &notOwnedError{kind: "configmap", name: cm.Name, uid: artifact.UID, action: "refusing to use it"}
		}
	}

	return nil
}

// notOwnedError is returned when an object the OSArtifact needs already exists
// under the expected name but is not owned by that OSArtifact.
type notOwnedError struct {
	kind   string
	name   string
	uid    types.UID
	action string
}

func (e *notOwnedError) Error() string {
	return fmt.Sprintf("%s %q already exists and is not owned by this OSArtifact (uid=%s); %s", e.kind, e.name, e.uid, e.action)
}

// recordNotOwned writes a notOwnedError into the OSArtifact status message so users
// can see why the build does not start. It always returns the original error.
func (r *OSArtifactReconciler) recordNotOwned(ctx context.Context, artifact *buildv1alpha2.OSArtifact, err error) error {
	var notOwned *notOwnedError
	if !errors.As(err, &notOwned) {
		return err
	}
	latest := &buildv1alpha2.OSArtifact{}
	if getErr := r.Get(ctx, client.ObjectKeyFromObject(artifact), latest); getErr != nil {
		return err
	}
	if latest.Status.Message == err.Error() {
		return err
	}
	latest.Status.Message = err.Error()
	if updateErr := r.Status().Update(ctx, latest); updateErr != nil {
		log.FromContext(ctx).Error(updateErr, "failed to record ownership refusal in status")
	}
	return err
}

// recordInvalidSpec sets the OSArtifact to phase Error with the validation
// failure in status.message. Retrying cannot help until the spec is edited, so
// it returns nil once the status is written.
func (r *OSArtifactReconciler) recordInvalidSpec(ctx context.Context, artifact *buildv1alpha2.OSArtifact, validationErr error) error {
	message := invalidSpecMessagePrefix + validationErr.Error()
	latest := &buildv1alpha2.OSArtifact{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(artifact), latest); err != nil {
		return err
	}
	if latest.Status.Phase == buildv1alpha2.Error && latest.Status.Message == message {
		return nil
	}
	log.FromContext(ctx).Info("OSArtifact spec rejected", "reason", message)
	latest.Status.Phase = buildv1alpha2.Error
	latest.Status.Message = message
	return r.Status().Update(ctx, latest)
}

// ownedByArtifact reports whether obj carries an owner reference to the given OSArtifact.
func ownedByArtifact(obj metav1.Object, artifact *buildv1alpha2.OSArtifact) bool {
	for _, ref := range obj.GetOwnerReferences() {
		if ref.UID == artifact.UID {
			return true
		}
	}
	return false
}

func (r *OSArtifactReconciler) createPVC(ctx context.Context,
	artifact *buildv1alpha2.OSArtifact) (*corev1.PersistentVolumeClaim, error) {
	pvc := r.newArtifactPVC(artifact)
	if pvc.Labels == nil {
		pvc.Labels = map[string]string{}
	}
	pvc.Labels[artifactLabel] = artifactLabelValue(artifact)
	if err := controllerutil.SetOwnerReference(artifact, pvc, r.Scheme); err != nil {
		return pvc, err
	}
	if err := r.Create(ctx, pvc); err != nil {
		if apierrors.IsAlreadyExists(err) {
			// PVC already exists, fetch and return it
			existingPVC := &corev1.PersistentVolumeClaim{}
			if err := r.Get(ctx, client.ObjectKeyFromObject(pvc), existingPVC); err != nil {
				return pvc, err
			}
			if !ownedByArtifact(existingPVC, artifact) {
				return pvc, &notOwnedError{kind: "persistentvolumeclaim", name: pvc.Name, uid: artifact.UID, action: "refusing to use it"}
			}
			return existingPVC, nil
		}
		return pvc, err
	}

	return pvc, nil
}

func (r *OSArtifactReconciler) createBuilderPod(ctx context.Context, artifact *buildv1alpha2.OSArtifact,
	pvc *corev1.PersistentVolumeClaim) (*corev1.Pod, error) {
	pod := r.newBuilderPod(ctx, artifact, pvc)
	if pod.Labels == nil {
		pod.Labels = map[string]string{}
	}
	pod.Labels[artifactLabel] = artifactLabelValue(artifact)
	if err := controllerutil.SetOwnerReference(artifact, pod, r.Scheme); err != nil {
		return pod, err
	}

	if err := r.Create(ctx, pod); err != nil {
		return pod, err
	}

	return pod, nil
}

// checkSecretOwnership verifies that a Secret with the given name either does not exist
// or is owned by the specified OSArtifact. Returns an error if the Secret exists and is
// not owned by this OSArtifact (whether it has another owner or no owner), so we never
// overwrite a user-created Secret that happens to match the rendered name.
func (r *OSArtifactReconciler) checkSecretOwnership(ctx context.Context, secretName, namespace string, owner *buildv1alpha2.OSArtifact) error {
	existingSecret := &corev1.Secret{}
	err := r.Get(ctx, client.ObjectKey{Name: secretName, Namespace: namespace}, existingSecret)
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to check for existing Secret: %w", err)
	}

	if err == nil {
		if metav1.IsControlledBy(existingSecret, owner) {
			return nil // already ours
		}
		return &notOwnedError{kind: "secret", name: secretName, uid: owner.UID, action: "refusing to update to prevent collision"}
	}
	return nil
}

// fetchAndRenderUserOCISpec fetches the user-defined OCI build definition from the
// referenced Secret and renders it with the provided template values (TemplateValuesFrom
// and TemplateValues). Returns empty string when artifact has no OCISpec.Ref.
func (r *OSArtifactReconciler) fetchAndRenderUserOCISpec(ctx context.Context, artifact *buildv1alpha2.OSArtifact) (string, error) {
	if artifact.Spec.Image.OCISpec == nil || artifact.Spec.Image.OCISpec.Ref == nil {
		return "", nil
	}
	ociRef := artifact.Spec.Image.OCISpec.Ref
	secret := &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Name: ociRef.Name, Namespace: artifact.Namespace}, secret); err != nil {
		return "", fmt.Errorf("failed to fetch OCI build definition secret %q: %w", ociRef.Name, err)
	}
	key := ociRef.Key
	if key == "" {
		key = OCISpecSecretKey
	}
	ociContent, ok := secret.Data[key]
	if !ok {
		return "", fmt.Errorf("key %q not found in secret %q", key, secret.Name)
	}
	values := map[string]string{}
	if valuesFrom := artifact.Spec.Image.OCISpec.TemplateValuesFrom; valuesFrom != nil {
		valuesSecret := &corev1.Secret{}
		if err := r.Get(ctx, client.ObjectKey{
			Name:      valuesFrom.Name,
			Namespace: artifact.Namespace,
		}, valuesSecret); err != nil {
			return "", fmt.Errorf("failed to fetch template values Secret %q: %w", valuesFrom.Name, err)
		}
		if valuesFrom.Key != "" {
			v, ok := valuesSecret.Data[valuesFrom.Key]
			if !ok {
				return "", fmt.Errorf("key %q not found in template values secret %q", valuesFrom.Key, valuesSecret.Name)
			}
			values[valuesFrom.Key] = string(v)
		} else {
			for k, v := range valuesSecret.Data {
				values[k] = string(v)
			}
		}
	}
	for k, v := range artifact.Spec.Image.OCISpec.TemplateValues {
		values[k] = v
	}
	rendered, err := renderOCIBuildTemplate(string(ociContent), values)
	if err != nil {
		return "", fmt.Errorf("failed to render OCI build template: %w", err)
	}
	return rendered, nil
}

// resolveFinalOCISpec builds the final OCI build definition and writes it to a Secret.
// When buildOptions is set: final = baseImageSection + userOciSpecContent (if any) + kairosInitSection.
// When only ociSpec: final = user's content (fetched and optionally template-rendered).
// The in-memory artifact.Spec.Image.OCISpec.Ref is set to the rendered Secret so the build pod uses it.
// No-op when image.ref is set (no build). Must be called when building (ref empty, buildOptions or ociSpec set).
func (r *OSArtifactReconciler) resolveFinalOCISpec(ctx context.Context, artifact *buildv1alpha2.OSArtifact) error {
	if artifact.Spec.Image.Ref != "" {
		return nil
	}
	hasBuildOptions := artifact.Spec.Image.BuildOptions != nil

	middleContent, err := r.fetchAndRenderUserOCISpec(ctx, artifact)
	if err != nil {
		return err
	}

	final := AssembleFinalOCISpec(hasBuildOptions, middleContent)

	// Ensure OCISpec and Ref exist in-memory so the volume mount and build container use the rendered secret.
	if artifact.Spec.Image.OCISpec == nil {
		artifact.Spec.Image.OCISpec = &buildv1alpha2.OCISpec{}
	}
	renderedSecretName := artifact.Name + "-rendered-ocispec"
	artifact.Spec.Image.OCISpec.Ref = &buildv1alpha2.SecretKeySelector{
		Name: renderedSecretName,
		Key:  OCISpecSecretKey,
	}

	if err := r.checkSecretOwnership(ctx, renderedSecretName, artifact.Namespace, artifact); err != nil {
		return err
	}
	renderedSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: renderedSecretName, Namespace: artifact.Namespace},
	}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, renderedSecret, func() error {
		if renderedSecret.Labels == nil {
			renderedSecret.Labels = make(map[string]string)
		}
		renderedSecret.Labels[artifactLabel] = artifactLabelValue(artifact)
		renderedSecret.StringData = map[string]string{OCISpecSecretKey: final}
		return controllerutil.SetControllerReference(artifact, renderedSecret, r.Scheme)
	}); err != nil {
		return fmt.Errorf("failed to create or update rendered OCI build definition secret: %w", err)
	}
	return nil
}

func (r *OSArtifactReconciler) startBuild(ctx context.Context,
	artifact *buildv1alpha2.OSArtifact) (ctrl.Result, error) {
	if err := artifact.Validate(); err != nil {
		return ctrl.Result{}, r.recordInvalidSpec(ctx, artifact, err)
	}

	// Resolve final OCI build definition (single path: assemble sections when buildOptions set, else user content only).
	if err := r.resolveFinalOCISpec(ctx, artifact); err != nil {
		return ctrl.Result{}, r.recordNotOwned(ctx, artifact, err)
	}

	err := r.CreateConfigMap(ctx, artifact)
	if err != nil {
		return ctrl.Result{}, r.recordNotOwned(ctx, artifact, err)
	}

	var pvc *corev1.PersistentVolumeClaim
	if artifact.Spec.Artifacts == nil || artifact.Spec.Artifacts.Volume == "" {
		var createErr error
		pvc, createErr = r.createPVC(ctx, artifact)
		if createErr != nil {
			return ctrl.Result{}, r.recordNotOwned(ctx, artifact, createErr)
		}
	}

	_, err = r.createBuilderPod(ctx, artifact, pvc)
	if err != nil {
		return ctrl.Result{}, err
	}

	// Refetch so we have the latest resourceVersion before status update (avoids 409 if the object was updated elsewhere).
	if err := r.Get(ctx, client.ObjectKeyFromObject(artifact), artifact); err != nil {
		return ctrl.Result{}, err
	}
	artifact.Status.Phase = buildv1alpha2.Building
	artifact.Status.Message = ""
	if err := r.Status().Update(ctx, artifact); err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

func (r *OSArtifactReconciler) checkBuild(ctx context.Context,
	artifact *buildv1alpha2.OSArtifact) (ctrl.Result, error) {
	var pods corev1.PodList
	if err := r.List(ctx, &pods, &client.ListOptions{
		LabelSelector: labels.SelectorFromSet(labels.Set{
			artifactLabel: artifactLabelValue(artifact),
		}),
	}); err != nil {
		return ctrl.Result{}, err
	}

	for _, pod := range pods.Items {
		switch pod.Status.Phase {
		case corev1.PodSucceeded:
			artifact.Status.Phase = buildv1alpha2.Exporting
			return ctrl.Result{}, r.Status().Update(ctx, artifact)
		case corev1.PodFailed:
			artifact.Status.Phase = buildv1alpha2.Error
			artifact.Status.Message = builderPodFailureMessage(&pod)
			return ctrl.Result{}, r.Status().Update(ctx, artifact)
		case corev1.PodPending, corev1.PodRunning:
			return ctrl.Result{}, nil
		}
	}

	return r.startBuild(ctx, artifact)
}

func (r *OSArtifactReconciler) checkExport(ctx context.Context,
	artifact *buildv1alpha2.OSArtifact) (ctrl.Result, error) {
	var jobs batchv1.JobList
	if err := r.List(ctx, &jobs, &client.ListOptions{
		LabelSelector: labels.SelectorFromSet(labels.Set{
			artifactLabel: artifactLabelValue(artifact),
		}),
	}); err != nil {
		return ctrl.Result{}, err
	}

	indexedJobs := make(map[string]*batchv1.Job, len(artifact.Spec.Exporters))
	for _, job := range jobs.Items {
		if job.GetAnnotations() != nil {
			if idx, ok := job.GetAnnotations()[artifactExporterIndexAnnotation]; ok {
				indexedJobs[idx] = &job
			}
		}
	}

	exportVol, err := volumeForExportArtifacts(ctx, r.Client, artifact)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed to resolve artifacts volume for export")
		return ctrl.Result{}, err
	}

	var succeeded int
	for i := range artifact.Spec.Exporters {
		idx := fmt.Sprintf("%d", i)

		job := indexedJobs[idx]
		if job == nil {
			job = &batchv1.Job{
				ObjectMeta: metav1.ObjectMeta{
					Name:      utils.TruncateNameWithHash(fmt.Sprintf("%s-export-%s", artifact.Name, idx), utils.KubernetesNameLengthLimit),
					Namespace: artifact.Namespace,
					Annotations: map[string]string{
						artifactExporterIndexAnnotation: idx,
					},
					Labels: map[string]string{
						artifactLabel: artifactLabelValue(artifact),
					},
				},
				Spec: artifact.Spec.Exporters[i],
			}
			// Default BackoffLimit to 0 so a failed export job does not retry (fail fast, report once).
			if job.Spec.BackoffLimit == nil {
				job.Spec.BackoffLimit = ptr(int32(0))
			}

			// Clean up template metadata to remove server-managed fields that shouldn't be in JobSpec.Template
			job.Spec.Template.ObjectMeta = metav1.ObjectMeta{
				Labels:      job.Spec.Template.Labels,
				Annotations: job.Spec.Template.Annotations,
			}

			job.Spec.Template.Spec.Volumes = append(job.Spec.Template.Spec.Volumes, exportVol)

			if err := controllerutil.SetOwnerReference(artifact, job, r.Scheme); err != nil {
				return ctrl.Result{}, err
			}

			if err := r.Create(ctx, job); err != nil {
				return ctrl.Result{}, err
			}

		} else if job.Spec.Completions == nil || *job.Spec.Completions == 1 {
			if job.Status.Succeeded > 0 {
				succeeded++
			} else if exportJobFailed(job) {
				artifact.Status.Phase = buildv1alpha2.Error
				artifact.Status.Message = exportJobFailureMessage(job)
				if err := r.Status().Update(ctx, artifact); err != nil {
					return ctrl.Result{}, err
				}
				return ctrl.Result{}, nil
			}
		} else if *job.Spec.BackoffLimit <= job.Status.Failed {
			artifact.Status.Phase = buildv1alpha2.Error
			artifact.Status.Message = exportJobFailureMessage(job)
			if err := r.Status().Update(ctx, artifact); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{}, nil
		}
	}

	if succeeded == len(artifact.Spec.Exporters) {
		artifact.Status.Phase = buildv1alpha2.Ready
		if err := r.Status().Update(ctx, artifact); err != nil {
			return ctrl.Result{}, err
		}
	}

	return ctrl.Result{}, nil
}

// builderPodFailureMessage returns a short message for a failed builder Pod, e.g. reason DeadlineExceeded.
func builderPodFailureMessage(pod *corev1.Pod) string {
	switch {
	case pod.Status.Reason != "" && pod.Status.Message != "":
		return fmt.Sprintf("builder pod %s failed: %s: %s", pod.Name, pod.Status.Reason, pod.Status.Message)
	case pod.Status.Reason != "":
		return fmt.Sprintf("builder pod %s failed: %s", pod.Name, pod.Status.Reason)
	case pod.Status.Message != "":
		return fmt.Sprintf("builder pod %s failed: %s", pod.Name, pod.Status.Message)
	default:
		return fmt.Sprintf("builder pod %s failed", pod.Name)
	}
}

// exportJobFailed returns true when the Job has permanently failed (e.g. backoffLimit exceeded).
func exportJobFailed(job *batchv1.Job) bool {
	for _, c := range job.Status.Conditions {
		if c.Status == corev1.ConditionTrue && (c.Type == batchv1.JobFailed || c.Type == batchv1.JobFailureTarget) {
			return true
		}
	}
	return false
}

// exportJobFailureMessage returns a short message for the Job failure (reason and/or message from status).
func exportJobFailureMessage(job *batchv1.Job) string {
	for _, c := range job.Status.Conditions {
		if c.Status == corev1.ConditionTrue && (c.Type == batchv1.JobFailed || c.Type == batchv1.JobFailureTarget) {
			if c.Message != "" {
				return fmt.Sprintf("export job %s failed: %s", job.Name, c.Message)
			}
			if c.Reason != "" {
				return fmt.Sprintf("export job %s failed: %s", job.Name, c.Reason)
			}
			break
		}
	}
	return fmt.Sprintf("export job %s failed", job.Name)
}

// SetupWithManager sets up the controller with the Manager.
func (r *OSArtifactReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&buildv1alpha2.OSArtifact{}).
		Watches(
			&corev1.Pod{},
			handler.EnqueueRequestsFromMapFunc(r.findOwningArtifact),
			builder.WithPredicates(predicate.ResourceVersionChangedPredicate{}),
		).
		Watches(
			&batchv1.Job{},
			handler.EnqueueRequestsFromMapFunc(r.findOwningArtifact),
			builder.WithPredicates(predicate.ResourceVersionChangedPredicate{}),
		).
		Complete(r)
}

func (r *OSArtifactReconciler) findOwningArtifact(_ context.Context, obj client.Object) []reconcile.Request {
	// The artifactLabel value is truncated, so it cannot be read back as a name. The
	// owner reference carries the full name and is set on every child this controller
	// creates.
	for _, ref := range obj.GetOwnerReferences() {
		if ref.Kind != osArtifactKind {
			continue
		}
		gv, err := schema.ParseGroupVersion(ref.APIVersion)
		if err != nil || gv.Group != buildv1alpha2.GroupVersion.Group {
			continue
		}
		return []reconcile.Request{
			{
				NamespacedName: types.NamespacedName{
					Name:      ref.Name,
					Namespace: obj.GetNamespace(),
				},
			},
		}
	}

	return nil
}
