package ignitionpayload

import (
	"context"
	"errors"
	"fmt"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/statuspatching"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// errSpecChangedAtCommit aborts a commit in commitIfSpecUnchanged.
var errSpecChangedAtCommit = errors.New("the spec was paused or changed before the rollout commit")

// commitIfSpecUnchanged commits mutate through commitStatus, unless the re-read CR is paused or at
// a different spec generation than the one this reconcile hashed (see "Pause" in the package doc).
// The optimistic lock turns any consumer write into a conflict, so the re-read always sees it. An
// aborted commit is not an error.
func (r *Reconciler) commitIfSpecUnchanged(ctx context.Context, p *generatorReconcile, mutate func(cr *hyperv1.IgnitionPayload)) error {
	err := r.commitStatus(ctx, p.cr, p.committedGen, func() error {
		if p.cr.Spec.Reconciliation == hyperv1.IgnitionPayloadReconciliationRolloutsPaused || p.cr.Generation != p.observedGen {
			return errSpecChangedAtCommit
		}
		mutate(p.cr)
		return nil
	})
	if errors.Is(err, errSpecChangedAtCommit) {
		return nil
	}
	return err
}

// commitStatus applies mutate through statuspatching.PatchStatus, guarded by committedGen (see
// "Guarded commits" in the package doc). It re-reads the CR uncached: PatchStatus re-reads into cr,
// and a lagging cached re-read would put a stale spec into cr, which the rest of the reconcile
// reads its inputs from.
//
// A re-read behind committedGen cannot happen with an uncached read, but is treated as a conflict
// so PatchStatus retries rather than mutating an older status. A re-read ahead of committedGen
// means another writer committed, and the commit aborts.
func (r *Reconciler) commitStatus(ctx context.Context, cr *hyperv1.IgnitionPayload, committedGen int64, mutate func() error) error {
	return statuspatching.PatchStatus(ctx, uncachedGetClient{Client: r.Client, reader: r.APIReader}, cr, func() error {
		switch got := cr.Status.Current.RolloutGeneration; {
		case got < committedGen:
			return apierrors.NewConflict(hyperv1.GroupVersion.WithResource("ignitionpayloads").GroupResource(), cr.Name,
				fmt.Errorf("re-read status.current is generation %d, behind committed generation %d", got, committedGen))
		case got > committedGen:
			return fmt.Errorf("status.current advanced to generation %d concurrently (expected %d)", got, committedGen)
		}
		return mutate()
	})
}

// uncachedGetClient serves Get from an uncached reader and everything else (Status().Patch in
// particular) from the embedded client. It lets statuspatching.PatchStatus re-read authoritative
// state each attempt without changing its optimistic-lock and conflict-retry behavior.
type uncachedGetClient struct {
	client.Client
	reader client.Reader
}

func (c uncachedGetClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	return c.reader.Get(ctx, key, obj, opts...)
}
