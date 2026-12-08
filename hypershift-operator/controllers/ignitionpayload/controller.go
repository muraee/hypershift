package ignitionpayload

import (
	"context"
	"errors"
	"fmt"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	ignserver "github.com/openshift/hypershift/ignition-server/controllers"
	"github.com/openshift/hypershift/support/backwardcompat"
	payloadstore "github.com/openshift/hypershift/support/ignitionpayload"
	"github.com/openshift/hypershift/support/releaseinfo"
	"github.com/openshift/hypershift/support/statuspatching"
	supportutil "github.com/openshift/hypershift/support/util"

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

// Reconcile runs in a fixed order:
//
//  1. Read the CR uncached (APIReader), so every decision below is made on committed status.
//  2. Teardown / finalizer.
//  3. Reclaim, independent of the generation inputs: sweep every generation below the committed
//     retention floor (sweepOrphans), then commit a higher floor once the consumer's watermark has
//     moved (advanceFloor). Reclaim never waits on a healthy config, and a generation is freed only by
//     a reconcile whose authoritative read already has it below the floor — so a just-retired
//     generation is freed by the next reconcile, which the commit's own watch event drives.
//  4. Re-issue the tokens of every retained generation that are past half their TTL. This needs no
//     inputs, so it runs even when another step fails.
//  5. Read inputs, validate, hash. A failure records PayloadGenerated=False with the spec generation
//     it processed (so a consumer gated on observedGeneration can still write the fix) and stops.
//  6. While spec.reconciliation is RolloutsPaused and the rollout inputs changed: stop (the tokens were already
//     re-issued). Otherwise rebaseline, rollout (prepare -> commit), or refresh (repair -> commit).
//
// Steps 3, 4, and 5-6 each run whatever the others return; their errors are returned together. A
// reconcile that ends without an error is requeued within tokenRefreshInterval, so the tokens are
// renewed on time even when no event arrives.
//
// Every status commit goes through commitStatus, which re-reads the CR uncached and guards the
// mutation against the generation this reconcile decided on.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	cr := &hyperv1.IgnitionPayload{}
	if err := r.APIReader.Get(ctx, req.NamespacedName, cr); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	owner := payloadstore.OwnerRef{Namespace: cr.Namespace, Name: cr.Name}

	// Teardown: free every remaining store entry for the CR, then drop the finalizer. The authored
	// userData Secrets are CR-owned and cascade-delete once the CR is gone.
	if !cr.DeletionTimestamp.IsZero() {
		if controllerutil.ContainsFinalizer(cr, storeCleanupFinalizer) {
			if err := r.freeAllGenerations(ctx, owner); err != nil {
				return ctrl.Result{}, err
			}
			controllerutil.RemoveFinalizer(cr, storeCleanupFinalizer)
			if err := r.Update(ctx, cr); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, nil
	}

	// Ensure the store-cleanup finalizer is present before we write anything to the store.
	if !controllerutil.ContainsFinalizer(cr, storeCleanupFinalizer) {
		controllerutil.AddFinalizer(cr, storeCleanupFinalizer)
		if err := r.Update(ctx, cr); err != nil {
			return ctrl.Result{}, err
		}
	}

	// committedGen is the status.current generation this reconcile decides on; commitStatus refuses to
	// apply a mutation against any other.
	committedGen := cr.Status.Current.RolloutGeneration

	// Reclaim, token renewal, and generation are independent: each runs whatever the others return,
	// and their errors are returned together so the reconcile requeues. Reclaim runs first, before
	// (and regardless of) the generation inputs; a reclaim failure (for example a store entry that
	// refuses deletion) only leaves unadvertised generations in place, so it must not stop the tokens
	// of retained generations from being renewed or a rollout from being generated. The floor is
	// raised even when the sweep fails: raising it does not depend on the sweep, which the next
	// reconcile retries.
	sweepErr := r.sweepOrphans(ctx, owner, cr)
	floorErr := r.advanceFloor(ctx, cr, committedGen)
	// Keep every retained generation's token fresh before anything that can fail on an input (a
	// missing ConfigMap, an invalid config, a paused CR): re-issuing needs none of the inputs, and a
	// token must never expire because another step keeps failing.
	currentUserDataReady, tokenErr := r.reissueRetainedTokens(ctx, cr, owner)
	// observedGen is the spec generation that generate processes, recorded as PayloadGenerated's
	// observedGeneration so consumers can tell whether status.current reflects their latest spec. It
	// is captured after reclaim, whose floor commit can re-read a newer spec into cr, so it is the
	// spec generate reads; it is not read from cr inside a later status commit, whose re-read may
	// carry a newer spec this reconcile never rendered.
	observedGen := cr.Generation
	// Generation decides on committedGen. If the floor commit's re-read found status.current already
	// past it (another writer committed in between), skip generation: a refresh would re-render
	// committedGen — now a retained, non-current generation — from the newer inputs. The floor commit
	// returned that as an error, so the reconcile requeues and re-decides on the newer status.
	var result ctrl.Result
	var err error
	if cr.Status.Current.RolloutGeneration == committedGen {
		result, err = r.generate(ctx, cr, owner, committedGen, observedGen, currentUserDataReady)
	}
	err = errors.Join(sweepErr, floorErr, tokenErr, err)
	// However generation ended (an invalid config, a spec changed at commit, ...), the next token
	// renewal is never more than half a TTL away. An error already requeues with backoff.
	if err == nil && cr.Status.Current.RolloutGeneration > 0 &&
		(result.RequeueAfter == 0 || result.RequeueAfter > r.tokenRefreshInterval()) {
		result.RequeueAfter = r.tokenRefreshInterval()
	}
	return result, err
}

// generate reads and validates the inputs the CR names and then rebaselines, rolls out, or refreshes
// (steps 5 and 6 of Reconcile).
// currentUserDataReady reports whether token renewal ensured the current generation's userData
// Secret earlier in the reconcile.
func (r *Reconciler) generate(ctx context.Context, cr *hyperv1.IgnitionPayload, owner payloadstore.OwnerRef, committedGen, observedGen int64, currentUserDataReady bool) (ctrl.Result, error) {
	// Read the credential/global-config inputs the CR names. Read failures are transient (the
	// referenced object may not exist yet) and requeue.
	inputs, err := r.readInputs(ctx, cr)
	if err != nil {
		return r.generationFailed(ctx, cr, observedGen, hyperv1.IgnitionPayloadInputsUnavailableReason, err)
	}

	// Validation gate: a manifest that fails defaulting/validation sets PayloadGenerated=False and
	// stops (no hash advance, no token, no rollout). A transient read error (e.g. a ConfigMap that
	// is briefly absent) is NOT a validation failure and requeues instead.
	resolved, err := resolveAndValidate(ctx, r.APIReader, r.Client, cr)
	if err != nil {
		var ve *validationError
		if errors.As(err, &ve) {
			return ctrl.Result{}, statuspatching.PatchStatusCondition(ctx, r.Client, cr, &cr.Status.Conditions, metav1.Condition{
				Type:               hyperv1.IgnitionPayloadPayloadGeneratedCondition,
				Status:             metav1.ConditionFalse,
				Reason:             hyperv1.IgnitionPayloadInvalidConfigReason,
				Message:            conditionMessage(err),
				ObservedGeneration: observedGen,
			})
		}
		return r.generationFailed(ctx, cr, observedGen, hyperv1.IgnitionPayloadInputsUnavailableReason, err)
	}

	// Resolve the release pullspec to its OCP version for the hashes, matching the deployed
	// ConfigGenerator.Hash() which keys on releaseImage.Version() (not the pullspec). A Lookup failure
	// is transient and requeues; it is not a config-validation failure.
	releaseImage, err := r.ReleaseProvider.Lookup(ctx, cr.Spec.ReleaseImage, inputs.pullSecret)
	if err != nil {
		return r.generationFailed(ctx, cr, observedGen, hyperv1.IgnitionPayloadInputsUnavailableReason, fmt.Errorf("failed to resolve release image %q: %w", cr.Spec.ReleaseImage, err))
	}

	// The full cluster-configuration gate hash (what CPO writes into the machine-config-server
	// ConfigMap) and the cloud-provider config hash come from the HostedControlPlane in this
	// namespace, matching exactly what CPO renders from so GetPayload's freshness gate passes. A
	// missing HCP is transient.
	hcp, err := r.getHostedControlPlane(ctx)
	if err != nil {
		return r.generationFailed(ctx, cr, observedGen, hyperv1.IgnitionPayloadInputsUnavailableReason, err)
	}
	hcConfigHash, err := backwardcompat.GetBackwardCompatibleConfigHash(hcp.Spec.Configuration)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to hash hosted cluster configuration: %w", err)
	}
	cloudConfigHash, err := r.cloudConfigHash(ctx, hcp)
	if err != nil {
		return r.generationFailed(ctx, cr, observedGen, hyperv1.IgnitionPayloadInputsUnavailableReason, err)
	}

	in := hashInputs{
		resolved:                resolved,
		releaseVersion:          releaseImage.Version(),
		pullSecretName:          cr.Spec.PullSecret.Name,
		pullSecretContent:       inputs.pullSecret,
		trustBundleName:         cr.Spec.AdditionalTrustBundle.Name,
		trustBundleContent:      inputs.trustBundle,
		osImageStream:           cr.Spec.OSImageStream.Name,
		additionalRolloutInputs: cr.Spec.AdditionalRolloutInputs,
		hcConfigHash:            hcConfigHash,
		cloudConfigHash:         cloudConfigHash,
	}
	identity := payloadIdentityHash(in)
	ro := rolloutHash(in)

	gen := genInputs{
		releaseImage:   cr.Spec.ReleaseImage,
		customConfig:   joinManifests(resolved),
		pullSecretHash: supportutil.HashSimple(inputs.pullSecret),
		// HashSimple formats its argument with %v, so it is type-sensitive: HashSimple([]byte(nil))
		// hashes "[]" while HashSimple("") hashes "". The MCO provider (LocalIgnitionProvider.GetPayload)
		// validates this against HashSimple(string(...)) of the fetched trust bundle — matching the
		// legacy token path, which hashed a string. Hash the string form so the two agree; otherwise an
		// empty (or any) trust bundle never matches and generation fails with "additionalTrustBundle
		// does not match hash". The pull secret is []byte on both sides, so it needs no conversion.
		trustBundleHash:     supportutil.HashSimple(string(inputs.trustBundle)),
		hcConfigurationHash: hcConfigHash,
		osImageStream:       cr.Spec.OSImageStream.Name,
		cloudConfigHash:     cloudConfigHash,
	}

	paused := cr.Spec.Reconciliation == hyperv1.IgnitionPayloadReconciliationRolloutsPaused

	// Rebaseline: if the stored formula version is older than the binary's, rewrite the stored
	// rollout hash to the new-formula value WITHOUT advancing rolloutGeneration. Serving identity
	// (rolloutGeneration, the store entry, the userData Secret, the node header) is keyed on the
	// generation, not the hash, so the rebaseline never orphans a live payload. It never runs while
	// paused, and its commit re-checks the authoritative re-read like the rollout commit does: the
	// inputs it hashed may be a consumer's partial or newer write, and recording their hash as the
	// baseline would swallow the rollout that write needs.
	if !paused && cr.Status.Current.RolloutGeneration > 0 && cr.Status.RolloutHashVersion < rolloutHashFormulaVersion {
		err := r.commitStatus(ctx, cr, committedGen, func() error {
			if cr.Spec.Reconciliation == hyperv1.IgnitionPayloadReconciliationRolloutsPaused || cr.Generation != observedGen {
				return errSpecChangedAtCommit
			}
			cr.Status.Current.RolloutHash = ro
			cr.Status.RolloutHashVersion = rolloutHashFormulaVersion
			return nil
		})
		if errors.Is(err, errSpecChangedAtCommit) {
			// The consumer's writes are spec changes, which trigger the reconcile that rebaselines (or
			// rolls out) from the current inputs.
			return ctrl.Result{}, nil
		}
		return ctrl.Result{RequeueAfter: r.tokenRefreshInterval()}, err
	}

	if cr.Status.Current.RolloutGeneration == 0 || ro != cr.Status.Current.RolloutHash ||
		cr.Status.RolloutHashVersion < rolloutHashFormulaVersion {
		if paused {
			return r.waitWhilePaused(ctx, cr, committedGen, observedGen)
		}
		return r.rollout(ctx, cr, owner, committedGen, observedGen, identity, ro, gen)
	}
	return r.refresh(ctx, cr, owner, committedGen, observedGen, identity, gen, currentUserDataReady)
}

// rollout advances rolloutGeneration as a prepare -> commit sequence, so no failure at any step leaves
// status naming a generation whose payload or userData Secret is gone:
//
//   - prepare: generate+store the new generation and author its userData Secret. Both are idempotent
//     and invisible until committed, so a render failure leaves every retained generation untouched
//     and servable (nodes booting on an older generation keep being served, and the draining MachineSet's
//     userData Secret survives).
//   - commit: a single guarded, optimistic-locked status patch sets the new current, raises the
//     retention floor if the cap requires it, and resets IgnitionReached. The guard (commitStatus)
//     ensures newGen is still committedGen+1, so a generation number is never bound to two rollout
//     identities. The commit re-checks the authoritative re-read and aborts if the consumer paused,
//     or changed the spec at all, after this reconcile read the CR: the optimistic lock turns any such
//     write into a conflict, so the re-read always sees it.
//
// Generations that fall below the committed floor are no longer advertised; the next reconcile's
// sweepOrphans frees them.
func (r *Reconciler) rollout(ctx context.Context, cr *hyperv1.IgnitionPayload, owner payloadstore.OwnerRef, committedGen, observedGen int64, identity, ro string, gen genInputs) (ctrl.Result, error) {
	newGen := committedGen + 1

	if _, err := r.Generator.ensurePayload(ctx, owner, newGen, identity, gen); err != nil {
		return r.generationFailed(ctx, cr, observedGen, hyperv1.IgnitionPayloadRenderFailedReason, err)
	}
	userDataName, err := r.ensureUserDataSecret(ctx, cr, owner, newGen)
	if err != nil {
		return r.generationFailed(ctx, cr, observedGen, hyperv1.IgnitionPayloadUserDataUnavailableReason, err)
	}
	current := hyperv1.PayloadReference{
		ConfigHash:        identity,
		RolloutHash:       ro,
		UserDataSecret:    hyperv1.SecretReference{Name: userDataName},
		RolloutGeneration: newGen,
	}
	if err := r.commitStatus(ctx, cr, committedGen, func() error {
		if cr.Spec.Reconciliation == hyperv1.IgnitionPayloadReconciliationRolloutsPaused || cr.Generation != observedGen {
			return errSpecChangedAtCommit
		}
		cr.Status.Current = current
		cr.Status.RolloutHashVersion = rolloutHashFormulaVersion
		setRetention(cr)
		apimeta.SetStatusCondition(&cr.Status.Conditions, metav1.Condition{
			Type: hyperv1.IgnitionPayloadIgnitionReachedCondition, Status: metav1.ConditionFalse,
			Reason: hyperv1.IgnitionPayloadNewGenerationReason, Message: "a new payload generation has not yet been reached by a node",
		})
		setPayloadGenerated(cr, observedGen)
		return nil
	}); err != nil {
		if errors.Is(err, errSpecChangedAtCommit) {
			// The prepared generation stays in the store above current and is reused (or replaced)
			// by the rollout that follows the consumer's writes.
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: r.tokenRefreshInterval()}, nil
}

// refresh is the Policy A path: the rollout hash is unchanged. It ensures the bytes behind the current
// generation match the payload identity (re-rendering in place on a management-side or
// credential-content change) and updates only configHash — never advancing rolloutGeneration. The
// retained generations' tokens are kept fresh earlier in Reconcile, for every reconcile.
//
// ensurePayload compares against the store's recorded hash, not status.configHash, so it also repairs
// a store entry that diverged from status (e.g. a late Put from an overlapping leader); when the store
// already matches it costs one store read and no render.
func (r *Reconciler) refresh(ctx context.Context, cr *hyperv1.IgnitionPayload, owner payloadstore.OwnerRef, committedGen, observedGen int64, identity string, gen genInputs, currentUserDataReady bool) (ctrl.Result, error) {
	if _, err := r.Generator.ensurePayload(ctx, owner, committedGen, identity, gen); err != nil {
		return r.generationFailed(ctx, cr, observedGen, hyperv1.IgnitionPayloadRenderFailedReason, err)
	}
	// The acknowledgment below points the consumer at the current generation's userData Secret, so it
	// must exist. Renewal earlier in the reconcile already ensured it unless it failed (renewal keeps
	// going when a Secret fails); only then retry here. Ensuring it again after a successful renewal
	// could read a cache that has not yet seen renewal's write and conflict.
	if !currentUserDataReady {
		if _, err := r.ensureUserDataSecret(ctx, cr, owner, committedGen); err != nil {
			return r.generationFailed(ctx, cr, observedGen, hyperv1.IgnitionPayloadUserDataUnavailableReason, err)
		}
	}
	// Update only configHash (rolloutGeneration is unchanged); the field-scoped optimistic patch
	// preserves a concurrent serving-tier IgnitionReached write.
	mutate := func(cr *hyperv1.IgnitionPayload) {
		cr.Status.Current.ConfigHash = identity
		setPayloadGenerated(cr, observedGen)
	}
	// Most reconciles of a CR whose rollout inputs did not change land here with nothing to record.
	// Skip the commit, and its uncached re-read, when the authoritative read already matches.
	desired := cr.DeepCopy()
	mutate(desired)
	if equality.Semantic.DeepEqual(desired.Status, cr.Status) {
		return ctrl.Result{RequeueAfter: r.tokenRefreshInterval()}, nil
	}
	if err := r.commitStatus(ctx, cr, committedGen, func() error {
		mutate(cr)
		return nil
	}); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: r.tokenRefreshInterval()}, nil
}

// waitWhilePaused handles a reconcile whose rollout inputs changed while the consumer has the CR
// paused. It neither rolls out nor refreshes: a refresh would re-render the current generation's bytes
// from rollout inputs that differ from the ones it was committed with, and those inputs may be a
// partial write. It reports PayloadGenerated=False (Paused) for the spec generation it saw. The
// retained generations' tokens are kept fresh earlier in Reconcile, so a long or stuck pause never lets
// a bootstrap token expire.
func (r *Reconciler) waitWhilePaused(ctx context.Context, cr *hyperv1.IgnitionPayload, committedGen, observedGen int64) (ctrl.Result, error) {
	if err := r.commitStatus(ctx, cr, committedGen, func() error {
		apimeta.SetStatusCondition(&cr.Status.Conditions, metav1.Condition{
			Type: hyperv1.IgnitionPayloadPayloadGeneratedCondition, Status: metav1.ConditionFalse, Reason: hyperv1.IgnitionPayloadPausedReason,
			Message:            "rollout inputs changed while spec.reconciliation is RolloutsPaused; waiting for the consumer to set it to Active",
			ObservedGeneration: observedGen,
		})
		return nil
	}); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: r.tokenRefreshInterval()}, nil
}
