package nodepool

import (
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/hypershift-operator/featuregate"

	configv1 "github.com/openshift/api/config/v1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestIgnitionPayloadConsumerEnabled is serial (no t.Parallel): it mutates the global management
// feature gate and restores it on return. Top-level tests run sequentially, so the flip is not observed
// by other tests.
func TestIgnitionPayloadConsumerEnabled(t *testing.T) {
	g := NewWithT(t)
	defer featuregate.ConfigureFeatureSet(string(configv1.Default))

	hc := &hyperv1.HostedCluster{}
	disabled := &hyperv1.HostedCluster{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{hyperv1.DisableIgnitionServerAnnotation: "true"}},
	}

	featuregate.ConfigureFeatureSet(string(configv1.Default))
	g.Expect(ignitionPayloadConsumerEnabled(hc, true)).To(BeFalse(), "gate off ⇒ legacy path")

	// The gate is not enabled in any feature set yet, so turn it on explicitly.
	g.Expect(featuregate.Gate().SetFromMap(map[string]bool{string(featuregate.IgnitionPayloadSystem): true})).To(Succeed())
	g.Expect(ignitionPayloadConsumerEnabled(hc, true)).To(BeTrue(), "gate on + CPO supports split ignition ⇒ new path")
	g.Expect(ignitionPayloadConsumerEnabled(hc, false)).To(BeFalse(), "gate on but CPO lacks split-ignition support ⇒ legacy path")
	g.Expect(ignitionPayloadConsumerEnabled(disabled, true)).To(BeFalse(), "ignition disabled on the HC ⇒ legacy path")
}
