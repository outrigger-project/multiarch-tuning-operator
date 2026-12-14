package operator

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	fakediscovery "k8s.io/client-go/discovery/fake"
	fakeclientset "k8s.io/client-go/kubernetes/fake"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllertest"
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
	env.expectEventEnqueuesOwner(t, &admissionv1.ValidatingAdmissionPolicy{ObjectMeta: ownedByCPPC("policy")})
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
