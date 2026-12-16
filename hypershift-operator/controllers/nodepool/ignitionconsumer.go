package nodepool

import (
	"context"
	"fmt"
	"strings"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/hypershift-operator/controllers/nodepool/ignitionconsumer"
	"github.com/openshift/hypershift/hypershift-operator/featuregate"
	"github.com/openshift/hypershift/support/capabilities"
	payloadstore "github.com/openshift/hypershift/support/ignitionpayload"
	"github.com/openshift/hypershift/support/releaseinfo"
	supportutil "github.com/openshift/hypershift/support/util"

	corev1 "k8s.io/api/core/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ignitionPayloadConsumerEnabled reports whether this NodePool takes the re-architected ignition path:
// the IgnitionPayloadSystem management feature gate is on (the HO deploys the split ignition
// components), the HostedCluster's CPO advertises support for it (it stands its own ignition
// components down), and the operator has not disabled ignition on the HostedCluster. When false, the
// legacy Token/CAPI path runs unchanged.
func ignitionPayloadConsumerEnabled(hcluster *hyperv1.HostedCluster, cpoSupportsIgnitionPayloadSystem bool) bool {
	if !featuregate.Gate().Enabled(featuregate.IgnitionPayloadSystem) {
		return false
	}
	// The HostedCluster annotation is the HyperShift Operator's latched take-over decision, set once
	// it observed the CPO's report. The take-over is one-way — a CPO that supports the split system
	// always supports it, its feature gate being fixed per image — so the CPO's report is never
	// consulted again: deleting it cannot flip a cluster back onto the legacy system, which nothing
	// supports once the components are taken over.
	_, latched := hcluster.Annotations[hyperv1.IgnitionPayloadSystemActiveAnnotation]
	if !latched {
		return false
	}
	// Without the CPO capability, the consumer must stay on the legacy path, or it would point
	// NodePools at a generator that never publishes their userData.
	if !cpoSupportsIgnitionPayloadSystem {
		return false
	}
	_, disabled := hcluster.Annotations[hyperv1.DisableIgnitionServerAnnotation]
	return !disabled
}

// reconcileIgnitionPayloadConsumerForNodePool is the gate-ON live wiring: it gathers the resolved
// consumer inputs, drives ignitionconsumer.Reconcile (CR authoring + projection + no-roll adoption),
// and sets the Token overrides CAPI uses to re-point Machines. It leaves token.Reconcile uncalled —
// the generator, not the Token, owns userdata on this path.
func (r *NodePoolReconciler) reconcileIgnitionPayloadConsumerForNodePool(ctx context.Context, token *Token, capi *CAPI,
	nodePool *hyperv1.NodePool, hcluster *hyperv1.HostedCluster, configGenerator *ConfigGenerator,
	releaseImage *releaseinfo.ReleaseImage, osStream, haproxyRaw, controlPlaneNamespace string,
	sharedIngressEndpoint hyperv1.APIEndpoint) error {
	token.ignitionPayloadConsumerActive = true

	existing, err := capi.currentUserDataSecretName(ctx)
	if err != nil {
		return fmt.Errorf("failed to read current userdata Secret name: %w", err)
	}

	userConfigs, err := configGenerator.getUserConfigs(ctx)
	if err != nil {
		return fmt.Errorf("failed to get user configs: %w", err)
	}
	sshKey, err := r.sshAuthorizedKey(ctx, hcluster)
	if err != nil {
		return fmt.Errorf("failed to read the hosted cluster's SSH key: %w", err)
	}
	var ntoConfigs []corev1.ConfigMap
	if capabilities.IsNodeTuningCapabilityEnabled(hcluster.Spec.Capabilities) {
		ntoConfigs, err = getNTOGeneratedConfig(ctx, configGenerator)
		if err != nil {
			return fmt.Errorf("failed to get NTO configs: %w", err)
		}
	}
	tuningHash, err := r.tuningInputHash(ctx, nodePool)
	if err != nil {
		return fmt.Errorf("failed to compute the tuning input hash: %w", err)
	}
	additionalRolloutInputs, err := endpointConfigString(ctx, r.Client, hcluster, sharedIngressEndpoint)
	if err != nil {
		return fmt.Errorf("failed to compute endpoint rollout input: %w", err)
	}

	in := ignitionconsumer.Inputs{
		ReleaseVersion:             releaseImage.Version(),
		OSStream:                   osStream,
		AdditionalRolloutInputs:    additionalRolloutInputs,
		UserConfigs:                userConfigs,
		SSHKey:                     sshKey,
		NTOConfigs:                 ntoConfigs,
		TuningInputHash:            tuningHash,
		HAProxyRaw:                 haproxyRaw,
		MachineSetName:             nodePool.GetName(),
		ExistingUserDataSecretName: existing,
	}

	store := payloadstore.NewSecretBackedStoreForClient(r.Client, controlPlaneNamespace)
	decision, err := ignitionconsumer.Reconcile(ctx, r.Client, store, nodePool, hcluster, in)
	if err != nil {
		return err
	}

	token.userDataSecretNameOverride = decision.UserDataSecretName
	token.inPlaceConfigVersionOverride = decision.InPlaceConfigVersion

	// On the one adoption reconcile, recreate not-yet-joined Machines that baked in stale userdata
	// before the content was refreshed in place. The cutoff is taken after the consumer copied the
	// content, so Machines created afterward (new userdata) are never candidates.
	if decision.SweepInFlight {
		if err := capi.sweepInFlightMachines(ctx, time.Now()); err != nil {
			return fmt.Errorf("failed to sweep in-flight Machines during adoption: %w", err)
		}
	}
	return nil
}

// sshAuthorizedKey returns the HostedCluster's authorized SSH key, or "" when it has none. The
// consumer embeds it in the core worker MachineConfigs it renders itself.
func (r *NodePoolReconciler) sshAuthorizedKey(ctx context.Context, hcluster *hyperv1.HostedCluster) (string, error) {
	if hcluster.Spec.SSHKey.Name == "" {
		return "", nil
	}
	secret := &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: hcluster.Namespace, Name: hcluster.Spec.SSHKey.Name}, secret); err != nil {
		return "", err
	}
	return string(secret.Data["id_rsa.pub"]), nil
}

// tuningInputHash identifies the NodePool's tuning inputs: a hash over its spec.tuningConfig
// references and their contents. The consumer's NTO adopt/track/defer rule compares it with the
// recorded adoption state, to tell NTO output that follows the pool's own tuning change from output
// re-rendered by a control-plane upgrade.
func (r *NodePoolReconciler) tuningInputHash(ctx context.Context, nodePool *hyperv1.NodePool) (string, error) {
	var parts []string
	for _, ref := range nodePool.Spec.TuningConfig {
		cm := &corev1.ConfigMap{}
		if err := r.Get(ctx, client.ObjectKey{Namespace: nodePool.Namespace, Name: ref.Name}, cm); err != nil {
			return "", err
		}
		parts = append(parts, ref.Name, supportutil.HashConfigMapData(cm.Data))
	}
	return supportutil.HashSimple(strings.Join(parts, ",")), nil
}
