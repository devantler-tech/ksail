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

	definitions := localGatewayDefinitions()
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

	for annotation, value := range map[string]string{"bundle-version": "v0.0.0", "channel": "standard"} {
		original := experimental.Annotations[standardGroup+"/"+annotation]
		experimental.Annotations[standardGroup+"/"+annotation] = value

		require.ErrorContains(
			t,
			ciliuminstaller.ValidateLocalGatewayAPICRDs(definitions),
			"unexpected definition or version",
			annotation,
		)

		experimental.Annotations[standardGroup+"/"+annotation] = original
	}
}

func TestLocalGatewayBundleRejectsInvalidStorageVersions(t *testing.T) {
	t.Parallel()

	for name, versions := range map[string][]apiextensionsv1.CustomResourceDefinitionVersion{
		"missing versions": nil,
		"no storage version": {
			{Name: "v1", Served: true},
		},
		"multiple storage versions": {
			{Name: "v1", Served: true, Storage: true},
			{Name: "v1beta1", Served: true, Storage: true},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			definitions := localGatewayDefinitions()
			definitions[0].Spec.Versions = versions
			require.ErrorContains(t,
				ciliuminstaller.ValidateLocalGatewayAPICRDs(definitions),
				"exactly one storage version",
			)
		})
	}
}

func localGatewayDefinitions() []apiextensionsv1.CustomResourceDefinition {
	definitions := make([]apiextensionsv1.CustomResourceDefinition, 0, 6)
	for _, plural := range []string{"gatewayclasses", "gateways", "httproutes", "referencegrants", "tlsroutes"} {
		definitions = append(
			definitions,
			localGatewayDefinition("gateway.networking.k8s.io", plural),
		)
	}

	return definitions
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
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{
				{Name: "v1", Served: true, Storage: true},
			},
		},
	}
}
