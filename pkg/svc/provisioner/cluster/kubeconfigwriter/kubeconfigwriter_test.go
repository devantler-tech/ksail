package kubeconfigwriter_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/kubeconfigwriter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

func TestWriteRoundTrip(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		contextName string
		server      string
		caData      []byte
		token       string
	}{
		{
			name:        "named cloud context",
			contextName: "operator-cluster",
			server:      "https://api.example.invalid:6443",
			caData: []byte(
				"-----BEGIN CERTIFICATE-----\nsynthetic-ca\n-----END CERTIFICATE-----\n",
			),
			token: "synthetic.bearer.token",
		},
		{
			name:        "quoted context and binary CA",
			contextName: "cluster: operator #1",
			server:      "https://192.0.2.1:443",
			caData:      []byte{0x00, 0x01, 0x7f, 0x80, 0xff, '\n'},
			token:       "synthetic-token:+/==",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			raw, err := kubeconfigwriter.Write(
				testCase.contextName,
				testCase.server,
				testCase.caData,
				testCase.token,
			)
			require.NoError(t, err)

			config, err := clientcmd.Load(raw)
			require.NoError(t, err)

			assertRoundTrip(
				t, config, testCase.contextName, testCase.server, testCase.caData, testCase.token,
			)
		})
	}
}

func assertRoundTrip(
	t *testing.T,
	config *clientcmdapi.Config,
	contextName, server string,
	caData []byte,
	token string,
) {
	t.Helper()

	require.Len(t, config.Clusters, 1)
	require.Len(t, config.AuthInfos, 1)
	require.Len(t, config.Contexts, 1)

	cluster, exists := config.Clusters[contextName]
	require.True(t, exists)
	require.NotNil(t, cluster)
	assert.Equal(t, server, cluster.Server)
	assert.Equal(t, caData, cluster.CertificateAuthorityData)

	authInfo, exists := config.AuthInfos[contextName]
	require.True(t, exists)
	require.NotNil(t, authInfo)
	assert.Equal(t, token, authInfo.Token)

	context, exists := config.Contexts[contextName]
	require.True(t, exists)
	require.NotNil(t, context)
	assert.Equal(t, contextName, context.Cluster)
	assert.Equal(t, contextName, context.AuthInfo)
	assert.Equal(t, contextName, config.CurrentContext)
}
