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

// errSpecChangedAtCommit aborts a rollout or rollout-hash rebaseline commit whose authoritative
// re-read finds the CR paused, or at a different metadata.generation than the one this reconcile
// processed: a consumer write pass started (or started and finished) after this reconcile read the
// CR, so the inputs it hashed may mix old and new inputs. The consumer's writes are spec changes,
// which trigger the reconcile that acts on the current inputs.
var errSpecChangedAtCommit = errors.New("the spec was paused or changed before the rollout commit")

// commitStatus applies mutate through statuspatching.PatchStatus, re-reading the CR through the
// APIReader (see uncachedGetClient) rather than the cache: PatchStatus re-reads into cr, and a cached
// re-read that lags the reconcile's authoritative read would put a stale spec into cr — which the
// rest of the reconcile then reads its inputs from — whenever the mutation turns out to be a no-op
// and PatchStatus returns without writing. The mutation is only valid against the status this
// reconcile decided on, identified by status.current == committedGen:
//
//   - re-read behind committedGen: cannot happen with an uncached re-read (status.current never
//     decreases), but is still treated as a Conflict so PatchStatus re-reads and retries rather than
//     mutating, and possibly silently skipping, a commit against an older status.
//   - re-read ahead of committedGen: another writer (e.g. an overlapping leader) committed since the
//     authoritative read. Abort; the next reconcile re-decides on the newer status.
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
