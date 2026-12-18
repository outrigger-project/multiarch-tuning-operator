package operator

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	fakediscovery "k8s.io/client-go/discovery/fake"
	fakeclientset "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllertest"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/openshift/multiarch-tuning-operator/api/common"
	"github.com/openshift/multiarch-tuning-operator/pkg/utils"
)

// TestEnsureVAPWatch_AvailabilityErrorIsReturned guards the error contract: a discovery failure must be reported to
// the caller (so reconcile() can requeue) and must neither register watches nor let the policy be created.
func TestEnsureVAPWatch_AvailabilityErrorIsReturned(t *testing.T) {
	g := NewWithT(t)
	transient := errors.New("service unavailable")
	env := newVAPWatchTestEnv(t,
		availabilityResult{err: transient},
		availabilityResult{available: true},
	)

	available, err := env.r.ensureVAPWatch(context.Background())
	g.Expect(err).To(MatchError(transient))
	g.Expect(available).To(BeFalse(), "the policy must not be created while availability is unknown")
	g.Expect(env.ctrl.watches.Load()).To(BeZero(), "no watch should be registered while availability is unknown")

	available, err = env.r.ensureVAPWatch(context.Background())
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(available).To(BeTrue())
	g.Expect(env.ctrl.watches.Load()).To(BeEquivalentTo(2))
	env.expectEventEnqueuesSingleton(t, &admissionv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: utils.EnoexecVAPName}})
}

// lockedInformer serializes the mutating calls on a controllertest.FakeInformer. The Kind source starts a
// goroutine per watch, and a watch that failed to sync keeps adding its handler while the retried watch adds
// another; the fake appends to a handler slice without a lock, unlike a real informer.
type lockedInformer struct {
	toolscache.SharedIndexInformer
	mu sync.Mutex
}

func (i *lockedInformer) AddEventHandler(handler toolscache.ResourceEventHandler) (toolscache.ResourceEventHandlerRegistration, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.SharedIndexInformer.AddEventHandler(handler)
}

func (i *lockedInformer) AddEventHandlerWithResyncPeriod(handler toolscache.ResourceEventHandler,
	resyncPeriod time.Duration) (toolscache.ResourceEventHandlerRegistration, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.SharedIndexInformer.AddEventHandlerWithResyncPeriod(handler, resyncPeriod)
}

func (i *lockedInformer) AddEventHandlerWithOptions(handler toolscache.ResourceEventHandler,
	options toolscache.HandlerOptions) (toolscache.ResourceEventHandlerRegistration, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.SharedIndexInformer.AddEventHandlerWithOptions(handler, options)
}

func (i *lockedInformer) AddIndexers(indexers toolscache.Indexers) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.SharedIndexInformer.AddIndexers(indexers)
}

func (i *lockedInformer) RemoveEventHandler(registration toolscache.ResourceEventHandlerRegistration) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.SharedIndexInformer.RemoveEventHandler(registration)
}

// TestEnsureVAPWatch_BindingWatchFailureIsRetried guards the per-resource watch flags: a binding watch that fails
// after the policy watch succeeded is retried on the next reconcile instead of being skipped forever.
func TestEnsureVAPWatch_BindingWatchFailureIsRetried(t *testing.T) {
	g := NewWithT(t)
	defaultTimeout := monitoringWatchSyncTimeout
	monitoringWatchSyncTimeout = 100 * time.Millisecond
	t.Cleanup(func() { monitoringWatchSyncTimeout = defaultTimeout })
	env := newVAPWatchTestEnv(t, availabilityResult{available: true})

	// The binding informer never syncs, as if its watch could not be started.
	bindingGVK := admissionv1.SchemeGroupVersion.WithKind("ValidatingAdmissionPolicyBinding")
	fakeBindingInformer := controllertest.NewFakeInformer()
	env.informers.InformersByGVK = map[schema.GroupVersionKind]toolscache.SharedIndexInformer{
		bindingGVK: &lockedInformer{SharedIndexInformer: fakeBindingInformer},
	}

	available, err := env.r.ensureVAPWatch(context.Background())
	g.Expect(err).To(HaveOccurred())
	g.Expect(available).To(BeFalse())
	g.Expect(env.r.vapWatched).To(BeTrue(), "the policy watch is registered")
	g.Expect(env.r.vapBindingWatched).To(BeFalse(), "a watch that did not sync is not registered")

	// The informer syncs: the next attempt registers the binding watch.
	fakeBindingInformer.Synced()
	available, err = env.r.ensureVAPWatch(context.Background())
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(available).To(BeTrue())
	g.Expect(env.r.vapBindingWatched).To(BeTrue())
	// The policy watch is registered once; the binding watch twice (the failed attempt and the retry).
	g.Expect(env.ctrl.watches.Load()).To(BeEquivalentTo(3), "the policy watch must not be re-registered")
}

// TestEnsureVAPWatch_EnqueuesSingletonWithoutOwnerRef guards the watch against ownerReferences stripping: the VAP
// and its binding are watched by name, so events on them enqueue the ClusterPodPlacementConfig singleton even when
// they carry no owner reference at all, while unrelated policies are ignored. Updates must be delivered when only
// the ownerReferences change (metadata-only tampering), but not on status/resourceVersion-only churn.
func TestEnsureVAPWatch_EnqueuesSingletonWithoutOwnerRef(t *testing.T) {
	g := NewWithT(t)
	env := newVAPWatchTestEnv(t, availabilityResult{available: true})

	available, err := env.r.ensureVAPWatch(context.Background())
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(available).To(BeTrue())

	// ownerReferences stripped: the name-based watch must still enqueue the singleton.
	env.expectEventEnqueuesSingleton(t, &admissionv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: utils.EnoexecVAPName}})
	env.expectEventEnqueuesSingleton(t, &admissionv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: utils.EnoexecVAPName}})

	// A metadata-only update that strips the ownerReferences must self-heal immediately.
	env.expectUpdateEnqueuesSingleton(t,
		&admissionv1.ValidatingAdmissionPolicy{
			ObjectMeta: ownedByCPPC(utils.EnoexecVAPName),
			Spec:       admissionv1.ValidatingAdmissionPolicySpec{FailurePolicy: ptr.To(admissionv1.Fail)},
		},
		&admissionv1.ValidatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: utils.EnoexecVAPName, Namespace: "test-namespace"},
			Spec:       admissionv1.ValidatingAdmissionPolicySpec{FailurePolicy: ptr.To(admissionv1.Fail)},
		})

	// Status/resourceVersion-only churn must not trigger a reconcile.
	env.expectEventDoesNotEnqueueSingleton(t, &admissionv1.ValidatingAdmissionPolicy{}, func(informer *controllertest.FakeInformer) {
		informer.Update(
			&admissionv1.ValidatingAdmissionPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: utils.EnoexecVAPName, ResourceVersion: "1"},
				Status:     admissionv1.ValidatingAdmissionPolicyStatus{ObservedGeneration: 1},
			},
			&admissionv1.ValidatingAdmissionPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: utils.EnoexecVAPName, ResourceVersion: "2"},
				Status:     admissionv1.ValidatingAdmissionPolicyStatus{ObservedGeneration: 1},
			})
	})

	// Unrelated policies are ignored.
	env.expectEventDoesNotEnqueueSingleton(t, &admissionv1.ValidatingAdmissionPolicy{}, func(informer *controllertest.FakeInformer) {
		informer.Add(&admissionv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: "unrelated-policy"}})
	})
}

// singletonRequest is the reconcile request that every VAP/Binding event must map to.
func singletonRequest() reconcile.Request {
	return reconcile.Request{NamespacedName: types.NamespacedName{Name: common.SingletonResourceObjectName}}
}

// expectEventEnqueuesSingleton injects a creation event for obj in its fake informer and expects the running
// controller to reconcile the ClusterPodPlacementConfig singleton, regardless of obj's ownerReferences.
func (e *monitoringTestEnv) expectEventEnqueuesSingleton(t *testing.T, obj client.Object) {
	t.Helper()
	g := NewWithT(t)
	informer, err := e.informers.FakeInformerFor(context.Background(), obj)
	g.Expect(err).NotTo(HaveOccurred())
	informer.Add(obj)
	g.Eventually(e.requests).WithTimeout(5*time.Second).Should(Receive(Equal(singletonRequest())),
		"an event on the %T named %q should enqueue the ClusterPodPlacementConfig singleton", obj, obj.GetName())
}

// expectUpdateEnqueuesSingleton injects an update event for oldObj/newObj in their fake informer and expects the
// running controller to reconcile the ClusterPodPlacementConfig singleton.
func (e *monitoringTestEnv) expectUpdateEnqueuesSingleton(t *testing.T, oldObj, newObj client.Object) {
	t.Helper()
	g := NewWithT(t)
	informer, err := e.informers.FakeInformerFor(context.Background(), newObj)
	g.Expect(err).NotTo(HaveOccurred())
	informer.Update(oldObj, newObj)
	g.Eventually(e.requests).WithTimeout(5*time.Second).Should(Receive(Equal(singletonRequest())),
		"an update on the %T named %q should enqueue the ClusterPodPlacementConfig singleton", newObj, newObj.GetName())
}

// expectEventDoesNotEnqueueSingleton runs trigger on the fake informer serving obj and expects no reconcile request
// to be enqueued in the aftermath.
func (e *monitoringTestEnv) expectEventDoesNotEnqueueSingleton(t *testing.T, obj client.Object, trigger func(*controllertest.FakeInformer)) {
	t.Helper()
	g := NewWithT(t)
	informer, err := e.informers.FakeInformerFor(context.Background(), obj)
	g.Expect(err).NotTo(HaveOccurred())
	trigger(informer)
	g.Consistently(e.requests).WithTimeout(500*time.Millisecond).WithPolling(50*time.Millisecond).ShouldNot(Receive(),
		"an event on a %T not matching the singleton watch must not enqueue anything", obj)
}

// TestVAPAvailableFunc_RequiresPolicyAndBinding guards the availability contract: the policy is useless without its
// binding, so a cluster serving only one of the two must be treated as not available (fail-open: no error).
func TestVAPAvailableFunc_RequiresPolicyAndBinding(t *testing.T) {
	g := NewWithT(t)
	groupVersion := admissionv1.SchemeGroupVersion.String()

	tests := []struct {
		name      string
		resources []*metav1.APIResourceList
		want      bool
	}{
		{
			name: "both served",
			resources: []*metav1.APIResourceList{{
				GroupVersion: groupVersion,
				APIResources: []metav1.APIResource{{Name: "validatingadmissionpolicies"}, {Name: "validatingadmissionpolicybindings"}},
			}},
			want: true,
		},
		{
			name: "policy only",
			resources: []*metav1.APIResourceList{{
				GroupVersion: groupVersion,
				APIResources: []metav1.APIResource{{Name: "validatingadmissionpolicies"}},
			}},
			want: false,
		},
		{
			name: "binding only",
			resources: []*metav1.APIResourceList{{
				GroupVersion: groupVersion,
				APIResources: []metav1.APIResource{{Name: "validatingadmissionpolicybindings"}},
			}},
			want: false,
		},
		{
			name:      "group/version not served",
			resources: nil,
			want:      false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientSet := fakeclientset.NewSimpleClientset()
			clientSet.Discovery().(*fakediscovery.FakeDiscovery).Resources = tt.resources

			available, err := vapResourcesAvailable(clientSet.Discovery())
			g.Expect(err).NotTo(HaveOccurred(), "an absent API is not an error")
			g.Expect(available).To(Equal(tt.want))
		})
	}
}

// TestVAPAvailableFunc_PropagatesDiscoveryErrors guards the fail-open contract: only a NotFound discovery error
// means "the API is not served". Any other discovery failure must be returned to the caller (and requeued) instead
// of being silently treated as unavailable.
func TestVAPAvailableFunc_PropagatesDiscoveryErrors(t *testing.T) {
	g := NewWithT(t)
	clientSet := fakeclientset.NewSimpleClientset()
	clientSet.Discovery().(*fakediscovery.FakeDiscovery).PrependReactor("get", "resource",
		func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewServiceUnavailable("discovery down")
		})

	available, err := vapResourcesAvailable(clientSet.Discovery())
	g.Expect(err).To(HaveOccurred(), "a discovery failure must not be swallowed")
	g.Expect(apierrors.IsServiceUnavailable(err)).To(BeTrue(), "the original discovery error must be propagated")
	g.Expect(available).To(BeFalse(), "the policy must not be created while availability is unknown")
}
