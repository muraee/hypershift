package ignitionpayload

import (
	"context"
	"errors"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	ignserver "github.com/openshift/hypershift/ignition-server/controllers"
	payloadstore "github.com/openshift/hypershift/support/ignitionpayload"
	"github.com/openshift/hypershift/support/releaseinfo"

	"k8s.io/apimachinery/pkg/api/equality"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	// storeCleanupFinalizer is removed only after every PayloadStore entry for the CR has been
	// freed. It keeps store reclamation consumer-agnostic (the consumer owns its own finalizer
	// separately), so a Karpenter-created CR's entries are freed even though Karpenter, not the
	// NodePool controller, drives its deletion.
	storeCleanupFinalizer = "hypershift.openshift.io/ignition-payload-store-cleanup"
)

// Reconciler generates ignition payloads for IgnitionPayload CRs: it reads the config the CR names,
// validates it, computes the payload-identity and rollout hashes, renders+stores payloads keyed by
// rollout identity (owner + rolloutGeneration), authors the pointer-ignition userData Secret, and
// advances status to drive rollouts.
type Reconciler struct {
	client.Client
	// APIReader is an uncached reader. Reconcile reads the CR through it once, so every decision —
	// the reclaim keep-set and the next rolloutGeneration — is made on committed status, never on an
	// informer that has not yet observed this controller's last commit. Two more inputs are read
	// through it, because watch streams for different kinds have no ordering between them:
	//   - the rollout ConfigMaps, which feed the rollout hash: a cached read could pair the CR's new
	//     spec with stale ConfigMap contents and commit a rollout of that mix, followed by a second
	//     rollout once the cache catches up;
	//   - the HostedControlPlane, whose configuration hash gates the render on the CPO's
	//     machine-config-server ConfigMap: a consumer only publishes a global-config rollout signal
	//     once the HostedControlPlane carries that configuration, so an uncached read guarantees
	//     the render is gated on a configuration at least as new as the signal.
	APIReader client.Reader
	Store     payloadstore.PayloadStore
	Generator *payloadGenerator
	Minter    TokenMinter
	// ReleaseProvider resolves a release-image pullspec to its OCP version for the rollout/identity
	// hashes (matching the deployed ConfigGenerator.Hash, which keys on releaseImage.Version()).
	ReleaseProvider releaseinfo.Provider
	Namespace       string

	// IgnitionCACert is the node-facing CA (PEM) embedded in authored userData so a booting node
	// trusts the serving tier. IgnitionServerEndpoint is the host[:port] the node fetches from.
	// Both are HCP-level facts injected at startup.
	IgnitionCACert         []byte
	IgnitionServerEndpoint string

	// TokenTTL bounds a minted token's validity; the userData token is re-issued once past half of
	// it. Defaults to defaultTokenTTL when zero.
	TokenTTL time.Duration

	// now is injectable for tests; defaults to time.Now.
	now func() time.Time
}

// ReconcilerConfig carries the dependencies the ignition-payload-controller wires into a Reconciler.
type ReconcilerConfig struct {
	Client client.Client
	// APIReader is an uncached reader (mgr.GetAPIReader()); see Reconciler.APIReader.
	APIReader              client.Reader
	Store                  payloadstore.PayloadStore
	Provider               ignserver.IgnitionProvider
	ReleaseProvider        releaseinfo.Provider
	Minter                 TokenMinter
	Namespace              string
	IgnitionCACert         []byte
	IgnitionServerEndpoint string
	TokenTTL               time.Duration
}

// NewReconciler builds a payload-controller Reconciler from its dependencies. It is the exported
// entry point for the ignition-payload-controller command.
func NewReconciler(cfg ReconcilerConfig) *Reconciler {
	return &Reconciler{
		Client:                 cfg.Client,
		APIReader:              cfg.APIReader,
		Store:                  cfg.Store,
		Generator:              &payloadGenerator{store: cfg.Store, provider: cfg.Provider},
		Minter:                 cfg.Minter,
		ReleaseProvider:        cfg.ReleaseProvider,
		Namespace:              cfg.Namespace,
		IgnitionCACert:         cfg.IgnitionCACert,
		IgnitionServerEndpoint: cfg.IgnitionServerEndpoint,
		TokenTTL:               cfg.TokenTTL,
	}
}

// generatorReconcile is what one Reconcile works on.
type generatorReconcile struct {
	cr    *hyperv1.IgnitionPayload
	owner payloadstore.OwnerRef
	// committedGen is the status.current generation this reconcile decides on. commitStatus refuses
	// to apply a mutation against any other.
	committedGen int64
	// observedGen is the spec generation generatePayload processes, recorded as PayloadGenerated's
	// observedGeneration so a consumer can tell whether status.current reflects its latest spec. It
	// is captured after reclaim, because the floor commit re-reads the CR and can bring in a newer
	// spec; that newer spec is the one generatePayload reads.
	observedGen int64
	// currentUserDataReady reports whether token renewal ensured the current generation's userData
	// Secret earlier in the reconcile.
	currentUserDataReady bool
}

// Reconcile runs in a fixed order:
//
//  1. Read the CR uncached, so every decision below is made on committed status.
//  2. Teardown, or ensure the store-cleanup finalizer.
//  3. Reclaim: free the generations below the committed retention floor, then raise the floor if
//     the consumer's watermark moved.
//  4. Renew the token of every retained generation that is past half its TTL.
//  5. Generate: read and validate the inputs, then roll out, refresh, rebaseline, or wait while
//     paused (see nextAction).
//
// Steps 3, 4, and 5 each run whatever the others return, and their errors are returned together:
// a reclaim or input failure must never let a token expire. A reconcile that ends without an error
// is requeued within tokenRefreshInterval once a generation exists, so tokens are renewed on time
// even when no event arrives.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	cr := &hyperv1.IgnitionPayload{}
	if err := r.APIReader.Get(ctx, req.NamespacedName, cr); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	owner := payloadstore.OwnerRef{Namespace: cr.Namespace, Name: cr.Name}

	if !cr.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.freeStoreOnDeletion(ctx, cr, owner)
	}
	if err := r.ensureFinalizer(ctx, cr); err != nil {
		return ctrl.Result{}, err
	}

	p := &generatorReconcile{cr: cr, owner: owner, committedGen: cr.Status.Current.RolloutGeneration}
	reclaimErr := r.reclaimUnretainedGenerations(ctx, p)
	var tokenErr error
	p.currentUserDataReady, tokenErr = r.reissueRetainedTokens(ctx, cr, owner)
	p.observedGen = cr.Generation

	// If the floor commit found status.current already past committedGen (another writer committed
	// in between), skip generation: a refresh would re-render committedGen, now a retained
	// non-current generation, from newer inputs. The floor commit returned that as an error, so the
	// reconcile requeues and decides again on the newer status.
	var generateErr error
	if cr.Status.Current.RolloutGeneration == p.committedGen {
		generateErr = r.generatePayload(ctx, p)
	}

	if err := errors.Join(reclaimErr, tokenErr, generateErr); err != nil {
		return ctrl.Result{}, err
	}
	if cr.Status.Current.RolloutGeneration == 0 {
		return ctrl.Result{}, nil
	}
	return ctrl.Result{RequeueAfter: r.tokenRefreshInterval()}, nil
}

// freeStoreOnDeletion frees every store entry of a deleted CR, then removes the store-cleanup finalizer. The
// userData Secrets are CR-owned and are garbage-collected with the CR.
func (r *Reconciler) freeStoreOnDeletion(ctx context.Context, cr *hyperv1.IgnitionPayload, owner payloadstore.OwnerRef) error {
	if !controllerutil.ContainsFinalizer(cr, storeCleanupFinalizer) {
		return nil
	}
	if err := r.freeAllGenerations(ctx, owner); err != nil {
		return err
	}
	controllerutil.RemoveFinalizer(cr, storeCleanupFinalizer)
	return r.Update(ctx, cr)
}

// ensureFinalizer adds the store-cleanup finalizer before anything is written to the store.
func (r *Reconciler) ensureFinalizer(ctx context.Context, cr *hyperv1.IgnitionPayload) error {
	if controllerutil.ContainsFinalizer(cr, storeCleanupFinalizer) {
		return nil
	}
	controllerutil.AddFinalizer(cr, storeCleanupFinalizer)
	return r.Update(ctx, cr)
}

// generatePayload reads and validates the inputs the CR names, then acts on them as nextAction decides. An
// input failure is recorded as PayloadGenerated=False for the processed spec generation, so a
// consumer gated on observedGeneration can still write the fix.
func (r *Reconciler) generatePayload(ctx context.Context, p *generatorReconcile) error {
	in, err := r.collectGenerationInputs(ctx, p.cr)
	if err != nil {
		return r.recordGenerationFailure(ctx, p, err)
	}
	switch nextAction(p.cr, in.rolloutHash) {
	case actionRollout:
		return r.rolloutNewGeneration(ctx, p, in)
	case actionRebaseline:
		return r.rebaselineRolloutHash(ctx, p, in)
	case actionWaitWhilePaused:
		return r.waitWhilePaused(ctx, p)
	default:
		return r.refreshCurrentGeneration(ctx, p, in)
	}
}

// generationAction is what generatePayload does with a valid set of inputs.
type generationAction int

const (
	// actionRefresh keeps the current generation's bytes in sync with the payload identity.
	actionRefresh generationAction = iota
	// actionRollout prepares and commits a new generation.
	actionRollout
	// actionRebaseline records the current generation's rollout hash under the binary's formula.
	actionRebaseline
	// actionWaitWhilePaused waits for the consumer to finish its write pass.
	actionWaitWhilePaused
)

// nextAction decides what generatePayload does with inputs whose rollout hash is rolloutHash:
//
//	status.current                          Active              RolloutsPaused
//	no generation yet                       rollout             wait
//	rollout hash from an older formula      rebaseline          wait
//	rollout hash differs                    rollout             wait
//	rollout hash matches                    refresh, whether paused or not
//
// A paused CR is mid-write: its rollout inputs may be a partial set, so they are neither rolled out
// nor recorded as the baseline, and the current generation is not re-rendered from them. A refresh
// is still safe while paused, because matching rollout inputs are the ones current was committed
// with.
func nextAction(cr *hyperv1.IgnitionPayload, rolloutHash string) generationAction {
	current := cr.Status.Current
	olderFormula := cr.Status.RolloutHashVersion < rolloutHashFormulaVersion
	upToDate := current.RolloutGeneration > 0 && !olderFormula && rolloutHash == current.RolloutHash
	switch {
	case upToDate:
		return actionRefresh
	case cr.Spec.Reconciliation == hyperv1.IgnitionPayloadReconciliationRolloutsPaused:
		return actionWaitWhilePaused
	case current.RolloutGeneration > 0 && olderFormula:
		return actionRebaseline
	default:
		return actionRollout
	}
}

// rolloutNewGeneration advances rolloutGeneration in two steps, so no failure leaves status naming a generation
// whose payload or userData Secret is missing:
//
//   - prepare: render and store the new generation and author its userData Secret. Both are
//     idempotent and invisible until committed, so a failure leaves every retained generation
//     servable.
//   - commit: one guarded status patch sets the new current, raises the retention floor if the cap
//     requires it, and resets IgnitionReached. The guard keeps newGen at committedGen+1, so a
//     generation number is never bound to two rollouts.
//
// A generation that falls below the committed floor is freed by the next reconcile's reclaim. If the
// commit is aborted (see commitIfSpecUnchanged), the prepared generation stays in the store above
// current, and the next rollout reuses or overwrites it.
func (r *Reconciler) rolloutNewGeneration(ctx context.Context, p *generatorReconcile, in generationInputs) error {
	newGen := p.committedGen + 1
	if _, err := r.Generator.ensurePayload(ctx, p.owner, newGen, in.identityHash, in.render); err != nil {
		return r.recordGenerationFailure(ctx, p, retryableFailure(hyperv1.IgnitionPayloadRenderFailedReason, err))
	}
	userDataName, err := r.ensureUserDataSecret(ctx, p.cr, p.owner, newGen)
	if err != nil {
		return r.recordGenerationFailure(ctx, p, retryableFailure(hyperv1.IgnitionPayloadUserDataUnavailableReason, err))
	}
	return r.commitIfSpecUnchanged(ctx, p, func(cr *hyperv1.IgnitionPayload) {
		cr.Status.Current = hyperv1.PayloadReference{
			ConfigHash:        in.identityHash,
			RolloutHash:       in.rolloutHash,
			UserDataSecret:    hyperv1.SecretReference{Name: userDataName},
			RolloutGeneration: newGen,
		}
		cr.Status.RolloutHashVersion = rolloutHashFormulaVersion
		setRetentionStatus(cr)
		apimeta.SetStatusCondition(&cr.Status.Conditions, metav1.Condition{
			Type: hyperv1.IgnitionPayloadIgnitionReachedCondition, Status: metav1.ConditionFalse,
			Reason: hyperv1.IgnitionPayloadNewGenerationReason, Message: "a new payload generation has not yet been reached by a node",
		})
		setPayloadGenerated(cr, p.observedGen)
	})
}

// rebaselineRolloutHash rewrites the stored rollout hash to the binary's formula without advancing
// rolloutGeneration. Serving identity (the store entry, the userData Secret, the node header) is
// keyed on the generation, not the hash, so a rebaseline never orphans a live payload.
func (r *Reconciler) rebaselineRolloutHash(ctx context.Context, p *generatorReconcile, in generationInputs) error {
	return r.commitIfSpecUnchanged(ctx, p, func(cr *hyperv1.IgnitionPayload) {
		cr.Status.Current.RolloutHash = in.rolloutHash
		cr.Status.RolloutHashVersion = rolloutHashFormulaVersion
	})
}

// refreshCurrentGeneration handles unchanged rollout inputs: it makes the current generation's stored bytes match
// the payload identity, re-rendering in place after a management-side or credential-content
// change, and records the identity in status.current.configHash. It never advances
// rolloutGeneration.
//
// ensurePayload compares against the store's recorded hash, not status, so it also repairs a store
// entry that diverged from status (for example a late Put from an overlapping leader). When the
// store already matches, it costs one store read and no render.
func (r *Reconciler) refreshCurrentGeneration(ctx context.Context, p *generatorReconcile, in generationInputs) error {
	if _, err := r.Generator.ensurePayload(ctx, p.owner, p.committedGen, in.identityHash, in.render); err != nil {
		return r.recordGenerationFailure(ctx, p, retryableFailure(hyperv1.IgnitionPayloadRenderFailedReason, err))
	}
	// The acknowledgment below points the consumer at the current userData Secret, so it must
	// exist. Token renewal already ensured it unless it failed (renewal keeps going when a Secret
	// fails); only then retry here. Ensuring it again after a successful renewal could read a cache
	// that has not yet seen renewal's write and conflict.
	if !p.currentUserDataReady {
		if _, err := r.ensureUserDataSecret(ctx, p.cr, p.owner, p.committedGen); err != nil {
			return r.recordGenerationFailure(ctx, p, retryableFailure(hyperv1.IgnitionPayloadUserDataUnavailableReason, err))
		}
	}
	mutate := func(cr *hyperv1.IgnitionPayload) {
		cr.Status.Current.ConfigHash = in.identityHash
		setPayloadGenerated(cr, p.observedGen)
	}
	// Most reconciles land here with nothing to record: skip the commit and its uncached re-read.
	desired := p.cr.DeepCopy()
	mutate(desired)
	if equality.Semantic.DeepEqual(desired.Status, p.cr.Status) {
		return nil
	}
	return r.commitStatus(ctx, p.cr, p.committedGen, func() error {
		mutate(p.cr)
		return nil
	})
}

// waitWhilePaused reports PayloadGenerated=False (Paused) for a CR whose rollout inputs changed while
// the consumer has it paused. Tokens are renewed earlier in Reconcile, so a long or stuck pause never
// lets one expire.
func (r *Reconciler) waitWhilePaused(ctx context.Context, p *generatorReconcile) error {
	return r.commitStatus(ctx, p.cr, p.committedGen, func() error {
		apimeta.SetStatusCondition(&p.cr.Status.Conditions, metav1.Condition{
			Type: hyperv1.IgnitionPayloadPayloadGeneratedCondition, Status: metav1.ConditionFalse, Reason: hyperv1.IgnitionPayloadPausedReason,
			Message:            "rollout inputs changed while spec.reconciliation is RolloutsPaused; waiting for the consumer to set it to Active",
			ObservedGeneration: p.observedGen,
		})
		return nil
	})
}
