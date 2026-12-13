package ciliuminstaller_test

import (
	"testing"

	ciliuminstaller "github.com/devantler-tech/ksail/v7/pkg/svc/installer/cni/cilium"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gatewayapiconsts "sigs.k8s.io/gateway-api/pkg/consts"
)

func TestLocalGatewayBundleIncludesExperimentalDefinitions(t *testing.T) {
	t.Parallel()

	const standardGroup = "gateway.networking.k8s.io"

	definitions := make([]apiextensionsv1.CustomResourceDefinition, 0, 7)

	for _, plural := range []string{"gatewayclasses", "gateways", "httproutes", "referencegrants", "tlsroutes"} {
		definitions = append(definitions, localGatewayDefinition(standardGroup, plural))
	}

	experimental := localGatewayDefinition("gateway.networking.x-k8s.io", "xbackends")
	definitions = append(definitions, experimental)

	require.NoError(t, ciliuminstaller.ValidateLocalGatewayAPICRDs(definitions))
	require.ErrorContains(
		t,
		ciliuminstaller.ValidateLocalGatewayAPICRDs(definitions[1:]),
		"missing gatewayclasses",
	)
	require.ErrorContains(
		t,
		ciliuminstaller.ValidateLocalGatewayAPICRDs(append(definitions, experimental)),
		"unexpected definition",
	)

	experimental.Annotations[standardGroup+"/bundle-version"] = "v0.0.0"

	require.ErrorContains(
		t,
		ciliuminstaller.ValidateLocalGatewayAPICRDs(definitions),
		"unexpected definition or version",
	)
}

func localGatewayDefinition(group, plural string) apiextensionsv1.CustomResourceDefinition {
	metadata := metav1.ObjectMeta{
		Name: plural + "." + group,
		Annotations: map[string]string{
			"gateway.networking.k8s.io/bundle-version": gatewayapiconsts.BundleVersion,
			"gateway.networking.k8s.io/channel":        "experimental",
		},
	}

	return apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metadata,
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: group,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: plural},
		},
	}
}
