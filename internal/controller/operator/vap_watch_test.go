package operator

import (
	"context"
	"errors"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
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
	env.informers.InformersByGVK = map[schema.GroupVersionKind]toolscache.SharedIndexInformer{
		bindingGVK: controllertest.NewFakeInformer(),
	}

	available, err := env.r.ensureVAPWatch(context.Background())
	g.Expect(err).To(HaveOccurred())
	g.Expect(available).To(BeFalse())
	g.Expect(env.r.vapWatched).To(BeTrue(), "the policy watch is registered")
	g.Expect(env.r.vapBindingWatched).To(BeFalse(), "a watch that did not sync is not registered")

	// The informer syncs: the next attempt registers the binding watch.
	env.informers.InformersByGVK[bindingGVK].(*controllertest.FakeInformer).Synced()
	available, err = env.r.ensureVAPWatch(context.Background())
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(available).To(BeTrue())
	g.Expect(env.r.vapBindingWatched).To(BeTrue())
	// The policy watch is registered once; the binding watch twice (the failed attempt and the retry).
	g.Expect(env.ctrl.watches.Load()).To(BeEquivalentTo(3), "the policy watch must not be re-registered")
}
