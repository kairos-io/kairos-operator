package controller

import (
	"context"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	kairosiov1alpha1 "github.com/kairos-io/kairos-operator/api/v1alpha1"
)

var _ = Describe("drainNode grace period", func() {
	// The Pod declares its own grace period, which the API server applies to a
	// DELETE that carries none. Keeping it different from every requested value
	// tells the two apart in the deletionGracePeriodSeconds the Pod ends up with.
	const podGracePeriod int64 = 45

	var (
		node       *corev1.Node
		podKey     types.NamespacedName
		reconciler *NodeOpReconciler
	)

	// asInt32 mirrors asBool: DrainOptions.GracePeriodSeconds is a *int32.
	asInt32 := func(i int32) *int32 { return &i }

	BeforeEach(func() {
		suffix := randStringRunes(5)
		node = &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "drain-grace-" + suffix}}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())

		// A Pod owned by a controller, so drainNode evicts it with the default
		// DrainOptions.Force. It names the node directly, since envtest runs no
		// scheduler, and it stays Pending, since envtest runs no kubelet.
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "workload-" + suffix,
				Namespace: "default",
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "apps/v1",
					Kind:       "ReplicaSet",
					Name:       "workload-" + suffix,
					UID:        types.UID("11111111-1111-1111-1111-111111111111"),
					Controller: asBool(true),
				}},
			},
			Spec: corev1.PodSpec{
				NodeName:                      node.Name,
				TerminationGracePeriodSeconds: ptr(podGracePeriod),
				Containers: []corev1.Container{{
					Name:  "workload",
					Image: "workload:latest",
				}},
			},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		podKey = client.ObjectKeyFromObject(pod)

		reconciler = &NodeOpReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
	})

	AfterEach(func() {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: podKey.Name, Namespace: podKey.Namespace}}
		Expect(client.IgnoreNotFound(
			k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0)),
		)).To(Succeed())
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, node))).To(Succeed())
	})

	// drainedPod runs a drain and returns the Pod the API server kept, which is
	// terminating and carries the grace period the DELETE asked for.
	drainedPod := func(opts *kairosiov1alpha1.DrainOptions) *corev1.Pod {
		GinkgoHelper()
		remaining, err := reconciler.drainNode(ctx, node, opts, metav1.Time{})
		Expect(err).NotTo(HaveOccurred())
		Expect(remaining).To(ConsistOf(podKey.String()), "an evicted Pod keeps the node busy until it is gone")

		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, podKey, pod)).To(Succeed())
		Expect(pod.DeletionTimestamp).ToNot(BeNil(), "the workload Pod should be terminating")
		Expect(pod.DeletionGracePeriodSeconds).ToNot(BeNil())
		return pod
	}

	It("evicts with the requested grace period", func() {
		pod := drainedPod(&kairosiov1alpha1.DrainOptions{GracePeriodSeconds: asInt32(30)})
		Expect(*pod.DeletionGracePeriodSeconds).To(Equal(int64(30)))
	})

	It("evicts with the Pod's own grace period when none is configured", func() {
		pod := drainedPod(&kairosiov1alpha1.DrainOptions{})
		Expect(*pod.DeletionGracePeriodSeconds).To(Equal(podGracePeriod))
	})

	It("evicts with the Pod's own grace period when a negative one is configured", func() {
		// The CRD documents a negative value as "use the grace period the Pod
		// declares", which is what the API server applies to a DELETE that
		// carries no grace period.
		pod := drainedPod(&kairosiov1alpha1.DrainOptions{GracePeriodSeconds: asInt32(-1)})
		Expect(*pod.DeletionGracePeriodSeconds).To(Equal(podGracePeriod))
	})

	It("evicts immediately with a zero grace period", func() {
		opts := &kairosiov1alpha1.DrainOptions{GracePeriodSeconds: asInt32(0)}
		_, err := reconciler.drainNode(ctx, node, opts, metav1.Time{})
		Expect(err).NotTo(HaveOccurred())

		Eventually(func() bool {
			err := k8sClient.Get(ctx, podKey, &corev1.Pod{})
			return apierrors.IsNotFound(err)
		}).Should(BeTrue(), "a zero grace period should remove the Pod at once")
	})
})

var _ = Describe("drainNode static Pods", func() {
	var (
		node       *corev1.Node
		podKey     types.NamespacedName
		reconciler *NodeOpReconciler
	)

	BeforeEach(func() {
		suffix := randStringRunes(5)
		node = &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "drain-static-" + suffix}}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())

		// The kubelet publishes a static Pod to the API server as a mirror
		// Pod owned by its Node. Deleting the mirror Pod makes the kubelet
		// publish a new one, so the Pod never leaves the node.
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "kube-apiserver-" + suffix,
				Namespace:   "default",
				Annotations: map[string]string{"kubernetes.io/config.mirror": "0123456789abcdef"},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "v1",
					Kind:       "Node",
					Name:       node.Name,
					UID:        node.UID,
					Controller: asBool(true),
				}},
			},
			Spec: corev1.PodSpec{
				NodeName:   node.Name,
				Containers: []corev1.Container{{Name: "apiserver", Image: "apiserver:latest"}},
			},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		podKey = client.ObjectKeyFromObject(pod)

		reconciler = &NodeOpReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
	})

	AfterEach(func() {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: podKey.Name, Namespace: podKey.Namespace}}
		Expect(client.IgnoreNotFound(
			k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0)),
		)).To(Succeed())
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, node))).To(Succeed())
	})

	It("neither evicts a mirror Pod nor waits for it", func() {
		remaining, err := reconciler.drainNode(ctx, node, &kairosiov1alpha1.DrainOptions{}, metav1.Time{})
		Expect(err).NotTo(HaveOccurred())
		Expect(remaining).To(BeEmpty(), "the kubelet recreates a deleted mirror Pod, so waiting for it never ends")

		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, podKey, pod)).To(Succeed())
		Expect(pod.DeletionTimestamp).To(BeNil(), "kubectl drain leaves mirror Pods alone")
	})
})

// reversedPodList lists Pods in the reverse of the order the API server gives.
// The controller reads Pods from an informer cache, which hands them out in an
// arbitrary order, while the uncached client of these specs returns them
// sorted.
type reversedPodList struct {
	client.Client
}

func (c reversedPodList) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := c.Client.List(ctx, list, opts...); err != nil {
		return err
	}
	if pods, ok := list.(*corev1.PodList); ok {
		slices.Reverse(pods.Items)
	}
	return nil
}

var _ = Describe("drainNode Pod order", func() {
	It("reports the Pods left on the node in the same order whatever order they are listed in", func() {
		suffix := randStringRunes(5)
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "drain-order-" + suffix}}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, node))).To(Succeed()) })

		names := []string{"a", "b", "c", "d"}
		want := make([]string, 0, len(names))
		for _, name := range names {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "order-" + name + "-" + suffix,
					Namespace: "default",
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "order-" + suffix,
						UID: types.UID("11111111-1111-1111-1111-111111111111"), Controller: asBool(true),
					}},
				},
				Spec: corev1.PodSpec{NodeName: node.Name, Containers: []corev1.Container{{Name: "c", Image: "c:latest"}}},
			}
			Expect(k8sClient.Create(ctx, pod)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0)))).To(Succeed())
			})
			want = append(want, client.ObjectKeyFromObject(pod).String())
		}

		reconciler := &NodeOpReconciler{Client: reversedPodList{Client: k8sClient}, Scheme: k8sClient.Scheme()}
		remaining, err := reconciler.drainNode(ctx, node, &kairosiov1alpha1.DrainOptions{}, metav1.Time{})
		Expect(err).NotTo(HaveOccurred())
		Expect(remaining).To(Equal(want),
			"the list goes into the status message, and a message that changes between passes is written, which triggers another pass")
	})
})

var _ = Describe("drainNode Pods created after the drain started", func() {
	var (
		node       *corev1.Node
		pod        *corev1.Pod
		reconciler *NodeOpReconciler
	)

	BeforeEach(func() {
		suffix := randStringRunes(5)
		node = &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "drain-since-" + suffix}}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, node))).To(Succeed()) })

		// A Pod that tolerates the taint of a cordoned node, which its
		// controller creates anew each time it is evicted.
		pod = &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "tolerant-" + suffix,
				Namespace: "default",
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "tolerant-" + suffix,
					UID: types.UID("11111111-1111-1111-1111-111111111111"), Controller: asBool(true),
				}},
			},
			Spec: corev1.PodSpec{
				NodeName:    node.Name,
				Tolerations: []corev1.Toleration{{Key: corev1.TaintNodeUnschedulable, Operator: corev1.TolerationOpExists}},
				Containers:  []corev1.Container{{Name: "c", Image: "c:latest"}},
			},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0)))).To(Succeed())
		})
		reconciler = &NodeOpReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
	})

	It("leaves a Pod that appeared after the drain started alone, as kubectl drain does", func() {
		started := metav1.NewTime(time.Now().Add(-time.Hour))
		remaining, err := reconciler.drainNode(ctx, node, &kairosiov1alpha1.DrainOptions{}, started)
		Expect(err).NotTo(HaveOccurred())
		Expect(remaining).To(BeEmpty(),
			"a replacement that lands on the cordoned node would be evicted again on every pass until the drain times out")

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(Succeed())
		Expect(pod.DeletionTimestamp).To(BeNil())
	})

	It("evicts a Pod that was there when the drain started", func() {
		started := metav1.NewTime(time.Now().Add(time.Hour))
		remaining, err := reconciler.drainNode(ctx, node, &kairosiov1alpha1.DrainOptions{}, started)
		Expect(err).NotTo(HaveOccurred())
		Expect(remaining).To(ConsistOf(client.ObjectKeyFromObject(pod).String()))
	})
})
