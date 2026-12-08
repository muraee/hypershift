package ignitionpayload

import (
	"context"
	"fmt"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/manifests"
	supportutil "github.com/openshift/hypershift/support/util"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// trustBundleKey is the ConfigMap data key holding the additional trust bundle, matching the
// key GetPayload reads and hashes.
const trustBundleKey = "ca-bundle.crt"

// reconcileInputs are the credential bytes the CR names, read from its namespace.
type reconcileInputs struct {
	pullSecret  []byte
	trustBundle []byte
}

// readInputs reads the pull-secret and trust-bundle the CR references. A
// read failure is transient (the referenced object may not exist yet) and bubbles up as a requeue.
func (r *Reconciler) readInputs(ctx context.Context, cr *hyperv1.IgnitionPayload) (reconcileInputs, error) {
	pullSecret, err := r.readSecretKey(ctx, cr.Namespace, cr.Spec.PullSecret.Name, corev1.DockerConfigJsonKey)
	if err != nil {
		return reconcileInputs{}, err
	}
	trustBundle, err := readConfigMapKey(ctx, r.Client, cr.Namespace, cr.Spec.AdditionalTrustBundle.Name, trustBundleKey)
	if err != nil {
		return reconcileInputs{}, err
	}
	return reconcileInputs{pullSecret: pullSecret, trustBundle: trustBundle}, nil
}

// readSecretKey returns the bytes under key in the named Secret, or nil if name is empty.
func (r *Reconciler) readSecretKey(ctx context.Context, ns, name, key string) ([]byte, error) {
	if name == "" {
		return nil, nil
	}
	s := &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, s); err != nil {
		return nil, err
	}
	return s.Data[key], nil
}

// readConfigMapKey returns the bytes under key in the named ConfigMap, or nil if name is empty.
func readConfigMapKey(ctx context.Context, reader client.Reader, ns, name, key string) ([]byte, error) {
	if name == "" {
		return nil, nil
	}
	cm := &corev1.ConfigMap{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, cm); err != nil {
		return nil, err
	}
	return []byte(cm.Data[key]), nil
}

// getHostedControlPlane returns the single HostedControlPlane in the controller's namespace. Each
// PayloadController instance is scoped to one HCP namespace, so exactly one is expected; its absence
// is transient (requeue). Reading the in-namespace HCP keeps the generator consumer-agnostic — it is
// a namespace-level fact, not a back-reference to any one consumer's NodePool.
func (r *Reconciler) getHostedControlPlane(ctx context.Context) (*hyperv1.HostedControlPlane, error) {
	// Uncached: see Reconciler.APIReader.
	list := &hyperv1.HostedControlPlaneList{}
	if err := r.APIReader.List(ctx, list, client.InNamespace(r.Namespace)); err != nil {
		return nil, err
	}
	if len(list.Items) == 0 {
		return nil, fmt.Errorf("no HostedControlPlane found in namespace %q", r.Namespace)
	}
	return &list.Items[0], nil
}

// cloudConfigHash returns the hash of the platform cloud-provider config ConfigMap, mirroring
// ConfigGenerator.GetCloudConfigHash: a value for Azure/OpenStack, "" for platforms without one
// (e.g. AWS/None) or when the ConfigMap is not yet present.
func (r *Reconciler) cloudConfigHash(ctx context.Context, hcp *hyperv1.HostedControlPlane) (string, error) {
	var cm *corev1.ConfigMap
	switch hcp.Spec.Platform.Type {
	case hyperv1.AzurePlatform:
		cm = manifests.AzureProviderConfig(r.Namespace)
	case hyperv1.OpenStackPlatform:
		cm = manifests.OpenStackProviderConfig(r.Namespace)
	default:
		return "", nil
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(cm), cm); err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", fmt.Errorf("failed to get cloud config ConfigMap %s/%s: %w", cm.Namespace, cm.Name, err)
	}
	return supportutil.HashConfigMapData(cm.Data), nil
}
