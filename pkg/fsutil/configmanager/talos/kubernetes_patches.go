package talos

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	yamlv3 "gopkg.in/yaml.v3"
	"sigs.k8s.io/yaml"
)

var (
	errLegacyOIDCRequiredFields        = errors.New("issuer URL and client ID are required")
	errLegacyOIDCCAMissing             = errors.New("CA content is missing")
	errLegacyOIDCUnsupportedExtraArg   = errors.New("unsupported legacy OIDC extra argument")
	errLegacyAPIServerFieldObject      = errors.New("expected an object")
	errLegacyAPIServerFieldObjectList  = errors.New("expected a list of objects")
	errLegacyUnsupportedAPIServerField = errors.New(
		"API server field has no Talos 1.14 KubeAPIServerConfig equivalent",
	)
	errLegacyAPIServerDeniedExtraArg = errors.New(
		"kube-apiserver extra argument is rejected by Talos 1.14",
	)
)

const (
	kubeAuthenticationConfigKind = "KubeAuthenticationConfig"
	kubeAuthorizationConfigKind  = "KubeAuthorizationConfig"
)

const (
	multiDocumentAPIVersion  = "v1alpha1"
	kubeAuthorizerConfigKind = "KubeAuthorizerConfig"
	apiVersionField          = "apiVersion"
	kindField                = "kind"

	legacyDisableDefaultCNIPatchYAML = `cluster:
  network:
    cni:
      name: none
`
	multiDocumentDisableDefaultCNIPatchYAML = `apiVersion: v1alpha1
kind: KubeFlannelCNIConfig
$patch: delete
`
	legacyAPIServerFeatureGatesPatchYAML = `cluster:
  apiServer:
    extraArgs:
      feature-gates: MutatingAdmissionPolicy=true
      runtime-config: admissionregistration.k8s.io/v1beta1=true
`
	multiDocumentAPIServerFeatureGatesPatchYAML = `apiVersion: v1alpha1
kind: KubeAPIServerConfig
extraArgs:
  feature-gates: MutatingAdmissionPolicy=true
  runtime-config: admissionregistration.k8s.io/v1beta1=true
`
)

const (
	kubeProxyConfigKind = "KubeProxyConfig"

	legacyNodePortAddressesPatchYAML = `cluster:
  proxy:
    extraArgs:
      nodeport-addresses: "0.0.0.0/0,::/0"
`
	multiDocumentNodePortAddressesPatchYAML = `apiVersion: v1alpha1
kind: KubeProxyConfig
config:
  nodePortAddresses:
    - 0.0.0.0/0
    - ::/0
`
)

// NodePortsOnEveryAddress lets kube-proxy serve NodePorts on every address of a node. Talos runs
// kube-proxy in nftables mode, which serves them on the node's main address only. On Hetzner that
// is the private one, while a nested cluster publishes its API on the public one. The Talos ingress
// firewall drops NodePorts as well, so its rule comes with it (see withNodePortRule). The Hetzner
// firewall then decides which ports can be reached from outside. Talos adds lists from several
// patches together, so a project that chooses the addresses itself keeps its patches unchanged.
// See: https://kubernetes.io/docs/reference/networking/virtual-ips/#migrating-from-iptables-mode-to-nftables
func NodePortsOnEveryAddress(
	patches []Patch,
	versionContract *talosconfig.VersionContract,
) []Patch {
	if setsNodePortAddresses(patches) {
		return patches
	}

	content := legacyNodePortAddressesPatchYAML
	if versionContract != nil && versionContract.MultidocKubernetesConfigSupported() {
		content = multiDocumentNodePortAddressesPatchYAML
	}

	return withNodePortRule(append(patches, Patch{
		Path:    "node-port-addresses",
		Scope:   PatchScopeControlPlane,
		Content: []byte(content),
	}))
}

// setsNodePortAddresses reports whether a patch chooses kube-proxy's NodePort addresses, as an
// argument or in its configuration file.
func setsNodePortAddresses(patches []Patch) bool {
	for _, patch := range patches {
		if slices.ContainsFunc(
			patchDocuments[proxyDocument](patch.Content),
			proxyDocument.setsNodePortAddresses,
		) {
			return true
		}

		for _, operations := range patchDocuments[[]jsonPatchOperation](patch.Content) {
			if slices.ContainsFunc(operations, jsonPatchOperation.setsNodePortAddresses) {
				return true
			}
		}
	}

	return false
}

// jsonPatchOperation is one step of a JSON patch, which Talos accepts for a single document.
type jsonPatchOperation struct {
	Path  string `yaml:"path"`
	Value any    `yaml:"value"`
}

// setsNodePortAddresses reads the step as the document it writes, because a step can also set a
// parent of the argument, such as /cluster/proxy.
func (o jsonPatchOperation) setsNodePortAddresses() bool {
	value := o.Value

	if o.Path != "" {
		segments := strings.Split(strings.TrimPrefix(o.Path, "/"), "/")
		for _, segment := range slices.Backward(segments) {
			value = map[string]any{segment: value}
		}
	}

	content, err := yamlv3.Marshal(value)
	if err != nil {
		return false
	}

	return slices.ContainsFunc(
		patchDocuments[proxyDocument](content),
		proxyDocument.setsNodePortAddresses,
	)
}

// proxyDocument holds the places where a Talos document can choose kube-proxy's NodePort addresses.
type proxyDocument struct {
	Kind      string         `yaml:"kind"`
	Config    map[string]any `yaml:"config"`
	ExtraArgs map[string]any `yaml:"extraArgs"`
	Cluster   struct {
		Proxy struct {
			ExtraArgs map[string]any `yaml:"extraArgs"`
		} `yaml:"proxy"`
	} `yaml:"cluster"`
}

func (d proxyDocument) setsNodePortAddresses() bool {
	_, legacy := d.Cluster.Proxy.ExtraArgs["nodeport-addresses"]
	_, argument := d.ExtraArgs["nodeport-addresses"]
	_, setting := d.Config["nodePortAddresses"]

	return legacy || (d.Kind == kubeProxyConfigKind && (argument || setting))
}

// OIDCPatchConfig contains the legacy OIDC flag values that map to a
// KubeAuthenticationConfig document in Talos 1.14.
type OIDCPatchConfig struct {
	IssuerURL            string
	ClientID             string
	UsernameClaim        string
	UsernamePrefix       string
	GroupsClaim          string
	GroupsPrefix         string
	CertificateAuthority string
}

// DisableDefaultCNIPatchYAML returns the version-appropriate Talos patch for
// disabling the built-in Flannel CNI.
func DisableDefaultCNIPatchYAML(multiDocument bool) string {
	if multiDocument {
		return multiDocumentDisableDefaultCNIPatchYAML
	}

	return legacyDisableDefaultCNIPatchYAML
}

// StructuredOIDCPatchYAML maps the legacy kube-apiserver OIDC flags to the
// structured authentication document required by Talos 1.14.
func StructuredOIDCPatchYAML(config OIDCPatchConfig) []byte {
	usernameClaim := config.UsernameClaim
	if usernameClaim == "" {
		usernameClaim = "sub"
	}

	usernamePrefix := config.UsernamePrefix
	if usernamePrefix == "-" {
		usernamePrefix = ""
	} else if usernamePrefix == "" && usernameClaim != "email" {
		usernamePrefix = config.IssuerURL + "#"
	}

	var builder strings.Builder
	builder.WriteString("apiVersion: v1alpha1\n")
	builder.WriteString("kind: KubeAuthenticationConfig\n")
	builder.WriteString("configuration:\n")
	builder.WriteString("  apiVersion: apiserver.config.k8s.io/v1beta1\n")
	builder.WriteString("  kind: AuthenticationConfiguration\n")
	builder.WriteString("  anonymous:\n")
	builder.WriteString("    enabled: true\n")
	builder.WriteString("    conditions:\n")
	builder.WriteString("      - path: /livez\n")
	builder.WriteString("      - path: /readyz\n")
	builder.WriteString("      - path: /healthz\n")
	builder.WriteString("  jwt:\n")
	builder.WriteString("    - issuer:\n")
	_, _ = fmt.Fprintf(&builder, "        url: %q\n", config.IssuerURL)
	builder.WriteString("        audiences:\n")
	_, _ = fmt.Fprintf(&builder, "          - %q\n", config.ClientID)

	if config.CertificateAuthority != "" {
		builder.WriteString("        certificateAuthority: |\n")

		for line := range strings.SplitSeq(
			strings.TrimRight(config.CertificateAuthority, "\n"),
			"\n",
		) {
			_, _ = fmt.Fprintf(&builder, "          %s\n", line)
		}
	}

	builder.WriteString("      claimMappings:\n")
	builder.WriteString("        username:\n")
	_, _ = fmt.Fprintf(&builder, "          claim: %q\n", usernameClaim)
	_, _ = fmt.Fprintf(&builder, "          prefix: %q\n", usernamePrefix)

	if config.GroupsClaim != "" {
		builder.WriteString("        groups:\n")
		_, _ = fmt.Fprintf(&builder, "          claim: %q\n", config.GroupsClaim)
		_, _ = fmt.Fprintf(&builder, "          prefix: %q\n", config.GroupsPrefix)
	}

	return []byte(builder.String())
}

func migrateKubernetesPatchesForContract(
	patches []Patch,
	versionContract *talosconfig.VersionContract,
) ([]Patch, error) {
	if versionContract == nil || !versionContract.MultidocKubernetesConfigSupported() {
		return patches, nil
	}

	migrated, err := prepareKubernetesPatchSet(patches)
	if err != nil {
		return nil, err
	}

	for idx := range migrated {
		content := strings.TrimSpace(string(migrated[idx].Content))

		switch content {
		case strings.TrimSpace(legacyDisableDefaultCNIPatchYAML):
			migrated[idx].Content = []byte(multiDocumentDisableDefaultCNIPatchYAML)
		case strings.TrimSpace(legacyAPIServerFeatureGatesPatchYAML):
			migrated[idx].Content = []byte(multiDocumentAPIServerFeatureGatesPatchYAML)

		default:
			content, found, migrationErr := migrateLegacyKubernetesPatch(
				migrated[idx],
			)
			if migrationErr != nil {
				return nil, migrationErr
			}

			if found {
				migrated[idx].Content = content
			}
		}
	}

	return scopeClusterControlPlaneKubernetesDocuments(nonemptyKubernetesPatches(migrated))
}

// scopeClusterControlPlaneKubernetesDocuments preserves the legacy meaning of
// cluster.apiServer patches. Before Talos 1.14 those fields lived in a shared
// patch but only affected control-plane machines. Their multi-document
// replacements are explicitly control-plane-only, so applying the source patch
// scope verbatim would make every worker config invalid. Non-API-server content
// from the same patch remains cluster-scoped.
func scopeClusterControlPlaneKubernetesDocuments(patches []Patch) ([]Patch, error) {
	scoped := make([]Patch, 0, len(patches))

	for _, patch := range patches {
		if patch.Scope != PatchScopeCluster {
			scoped = append(scoped, patch)

			continue
		}

		documents, err := decodeOrderedPatchDocuments(patch)
		if err != nil {
			return nil, err
		}

		hasControlPlaneDocument := false

		for _, document := range documents {
			kind, _ := document.document[kindField].(string)
			if isMigratedControlPlaneKind(kind) {
				hasControlPlaneDocument = true

				break
			}
		}

		if !hasControlPlaneDocument {
			scoped = append(scoped, patch)

			continue
		}

		for _, document := range documents {
			if kind, _ := document.document[kindField].(string); isMigratedControlPlaneKind(kind) {
				document.patch.Scope = PatchScopeControlPlane
			}

			scoped = append(scoped, document.patch)
		}
	}

	return scoped, nil
}

func isMigratedControlPlaneKind(kind string) bool {
	switch kind {
	case "KubeAPIServerConfig",
		"KubeAdmissionControlConfig",
		"KubeAuditPolicyConfig",
		"KubeAuthenticationConfig",
		"KubeAuthorizationConfig",
		"KubeAuthorizerConfig":
		return true
	default:
		return false
	}
}

type legacyAPIServerPatchValues struct {
	clusterDocument map[string]any
	cluster         map[string]any
	apiServer       map[string]any
	extraArgs       map[string]any
}

func migrateLegacyKubernetesPatch(
	patch Patch,
) ([]byte, bool, error) {
	documents, mapDocuments, err := decodeStrategicMergeDocuments(patch)
	if err != nil {
		return nil, false, err
	}

	if !mapDocuments {
		return patch.Content, false, nil
	}

	cniMigrated := migrateDisableDefaultCNIDocuments(documents)

	values, found := findLegacyAPIServerValues(documents)

	if !found && !cniMigrated {
		return patch.Content, false, nil
	}

	apiServerDocument, structuredDocuments, err := migrateAPIServerDocuments(
		values,
		found,
		patch.Path,
	)
	if err != nil {
		return nil, false, err
	}

	var cniDeleteDocument []byte
	if cniMigrated {
		cniDeleteDocument = []byte(multiDocumentDisableDefaultCNIPatchYAML)
	}

	content, err := marshalMigratedKubernetesDocuments(
		patch.Path,
		documents,
		apiServerDocument,
		structuredDocuments,
		cniDeleteDocument,
	)
	if err != nil {
		return nil, false, err
	}

	return content, true, nil
}

// migrateAPIServerDocuments migrates structured and API-server
// documents for a legacy kube-apiserver patch, returning them for marshaling. It is a no-op
// (all-nil) when the patch carries no legacy API-server values.
func migrateAPIServerDocuments(
	values *legacyAPIServerPatchValues,
	found bool,
	patchPath string,
) (map[string]any, []map[string]any, error) {
	if !found {
		return nil, nil, nil
	}

	err := values.rejectUnsupportedOIDCArgument(patchPath)
	if err != nil {
		return nil, nil, err
	}

	err = values.rejectDeniedAPIServerExtraArgs(patchPath)
	if err != nil {
		return nil, nil, err
	}

	structuredDocuments, err := values.migrateStructuredAPIServerDocuments(patchPath)
	if err != nil {
		return nil, nil, err
	}

	apiServerDocument, err := values.migrateAPIServerDocument(patchPath)
	if err != nil {
		return nil, nil, err
	}

	values.removeMigratedValues()

	return apiServerDocument, structuredDocuments, nil
}

// migrateDisableDefaultCNIDocuments structurally detects a disable-default-CNI edit
// (cluster.network.cni.name: none) across the patch documents and removes it so the caller
// can emit the Talos 1.14 KubeFlannelCNIConfig delete document instead. Any other
// cluster/network edits in the document are preserved. It returns true when such an edit was
// found. Without this, a variant disable-CNI patch (carrying comments, extra cluster.network
// edits, or a non-canonical layout) falls through to the API-server path, is left as the
// legacy cluster.network.cni.name: none, and the generated 1.14 config still emits a
// KubeFlannelCNIConfig document — bringing up both Flannel and the requested CNI. See
// ksail#6167.
func migrateDisableDefaultCNIDocuments(documents []map[string]any) bool {
	migrated := false

	for _, document := range documents {
		cluster, found := mapValue(document, "cluster")
		if !found {
			continue
		}

		network, found := mapValue(cluster, "network")
		if !found {
			continue
		}

		cni, found := mapValue(network, "cni")
		if !found {
			continue
		}

		if name, _ := cni["name"].(string); name != "none" {
			continue
		}

		delete(cni, "name")
		removeEmptyMap(network, "cni", cni)
		removeEmptyMap(cluster, "network", network)
		removeEmptyMap(document, "cluster", cluster)

		migrated = true
	}

	return migrated
}

func decodeStrategicMergeDocuments(patch Patch) ([]map[string]any, bool, error) {
	decoder := yamlv3.NewDecoder(bytes.NewReader(patch.Content))
	documents := []map[string]any{}

	for {
		var value any

		decodeErr := decoder.Decode(&value)
		if errors.Is(decodeErr, io.EOF) {
			break
		}

		if decodeErr != nil {
			return nil, false, fmt.Errorf(
				"decode Talos patch %q: %w",
				patch.Path,
				decodeErr,
			)
		}

		if value == nil {
			continue
		}

		document, isMap := value.(map[string]any)
		if !isMap {
			return nil, false, nil
		}

		if len(document) > 0 {
			documents = append(documents, document)
		}
	}

	return documents, true, nil
}

// Each input patch has already been split into independent documents.
func findLegacyAPIServerValues(documents []map[string]any) (*legacyAPIServerPatchValues, bool) {
	for _, document := range documents {
		cluster, found := mapValue(document, "cluster")
		if !found {
			continue
		}

		apiServer, found := mapValue(cluster, "apiServer")
		if !found {
			continue
		}

		extraArgs, _ := mapValue(apiServer, "extraArgs")

		return &legacyAPIServerPatchValues{
			clusterDocument: document, cluster: cluster, apiServer: apiServer, extraArgs: extraArgs,
		}, true
	}

	return nil, false
}

func (values *legacyAPIServerPatchValues) rejectUnsupportedOIDCArgument(patchPath string) error {
	if extraArg := unsupportedLegacyOIDCExtraArg(values.extraArgs); extraArg != "" {
		return fmt.Errorf(
			"migrate legacy OIDC patch %q: %w %q",
			patchPath,
			errLegacyOIDCUnsupportedExtraArg,
			extraArg,
		)
	}

	return nil
}

// rejectDeniedAPIServerExtraArgs fails the migration when extraArgs still carries an
// argument Talos 1.14 denies. It runs after the OIDC migration has popped the arguments it
// understands, so only arguments with no migration path reach it.
func (values *legacyAPIServerPatchValues) rejectDeniedAPIServerExtraArgs(
	patchPath string,
) error {
	extraArg, replacement := deniedAPIServerExtraArg(values.extraArgs)
	if extraArg == "" {
		return nil
	}

	return fmt.Errorf(
		"migrate legacy API server patch %q: %w: %q, use %s instead",
		patchPath,
		errLegacyAPIServerDeniedExtraArg,
		extraArg,
		replacement,
	)
}

// deniedAPIServerExtraArg returns the lexicographically smallest denied extra argument and
// the document replacing it, or empty strings when there is none. Picking the smallest keeps
// the reported argument stable when a patch carries several, since map order is random.
//
// The prefixes mirror KubeAPIServerConfigV1Alpha1.validateArgs in Talos 1.14.
// migrateAPIServerDocument copies extraArgs into KubeAPIServerConfig verbatim, so without
// this check a legacy patch carrying one of them migrates cleanly and is only rejected
// later, by Talos, at apply time. Translating them automatically would be lossy — the
// authorization family in particular has no faithful field-for-field mapping — so the
// migration fails with an actionable error instead. See ksail#6167.
func deniedAPIServerExtraArg(extraArgs map[string]any) (string, string) {
	deniedPrefixes := map[string]string{
		"anonymous-auth":         kubeAuthenticationConfigKind,
		"oidc-":                  kubeAuthenticationConfigKind,
		"authentication-config":  kubeAuthenticationConfigKind,
		"authorization-config":   kubeAuthorizationConfigKind,
		"authorization-mode":     kubeAuthorizationConfigKind,
		"authorization-webhook-": kubeAuthorizationConfigKind,
	}

	denied, replacement := "", ""

	for extraArg := range extraArgs {
		for prefix, document := range deniedPrefixes {
			if !strings.HasPrefix(extraArg, prefix) {
				continue
			}

			if denied == "" || extraArg < denied {
				denied, replacement = extraArg, document
			}

			break
		}
	}

	return denied, replacement
}

func unsupportedLegacyOIDCExtraArg(extraArgs map[string]any) string {
	unsupported := ""

	for extraArg := range extraArgs {
		if !strings.HasPrefix(extraArg, "oidc-") {
			continue
		}

		if unsupported == "" || extraArg < unsupported {
			unsupported = extraArg
		}
	}

	return unsupported
}

func (values *legacyAPIServerPatchValues) migrateStructuredAPIServerDocuments(
	patchPath string,
) ([]map[string]any, error) {
	documents, err := values.popNamedAPIServerDocuments(
		patchPath,
		"admissionControl",
		"KubeAdmissionControlConfig",
	)
	if err != nil {
		return nil, err
	}

	if auditPolicy, found := values.apiServer["auditPolicy"]; found {
		configuration, isMap := auditPolicy.(map[string]any)
		if !isMap {
			return nil, structuredAPIServerFieldTypeError(
				patchPath,
				"auditPolicy",
				errLegacyAPIServerFieldObject,
			)
		}

		delete(values.apiServer, "auditPolicy")

		documents = append(documents, map[string]any{
			apiVersionField: multiDocumentAPIVersion,
			kindField:       "KubeAuditPolicyConfig",
			"configuration": configuration,
		})
	}

	authorizerDocuments, err := values.popAuthorizerDocuments(patchPath)
	if err != nil {
		return nil, err
	}

	return append(documents, authorizerDocuments...), nil
}

func (values *legacyAPIServerPatchValues) popAuthorizerDocuments(
	patchPath string,
) ([]map[string]any, error) {
	documents, err := values.popNamedAPIServerDocuments(
		patchPath,
		"authorizationConfig",
		kubeAuthorizerConfigKind,
	)
	if err != nil {
		return nil, err
	}

	defaultAuthorizers := []struct {
		authorizerType string
		name           string
	}{
		{authorizerType: "Node", name: "node"},
		{authorizerType: "RBAC", name: "rbac"},
	}

	deletions := make([]map[string]any, 0, len(defaultAuthorizers))
	for _, defaultAuthorizer := range defaultAuthorizers {
		if shouldDeleteDefaultAuthorizer(
			documents,
			defaultAuthorizer.authorizerType,
			defaultAuthorizer.name,
		) {
			deletions = append(deletions, map[string]any{
				apiVersionField: multiDocumentAPIVersion,
				kindField:       kubeAuthorizerConfigKind,
				"name":          defaultAuthorizer.name,
				"$patch":        "delete",
			})
		}
	}

	return append(deletions, documents...), nil
}

func shouldDeleteDefaultAuthorizer(
	documents []map[string]any,
	authorizerType string,
	defaultName string,
) bool {
	hasType := false

	for _, document := range documents {
		currentType, _ := document["type"].(string)
		if currentType != authorizerType {
			continue
		}

		hasType = true

		name, _ := document["name"].(string)
		if name == defaultName {
			return false
		}
	}

	return hasType
}

func (values *legacyAPIServerPatchValues) popNamedAPIServerDocuments(
	patchPath string,
	field string,
	kind string,
) ([]map[string]any, error) {
	value, found := values.apiServer[field]
	if !found {
		return nil, nil
	}

	items, isList := value.([]any)
	if !isList {
		return nil, structuredAPIServerFieldTypeError(
			patchPath,
			field,
			errLegacyAPIServerFieldObjectList,
		)
	}

	documents := make([]map[string]any, 0, len(items))
	for index, item := range items {
		document, isMap := item.(map[string]any)
		if !isMap {
			return nil, fmt.Errorf(
				"migrate legacy API server patch %q field %q item %d: %w",
				patchPath,
				field,
				index,
				errLegacyAPIServerFieldObject,
			)
		}

		document[apiVersionField] = multiDocumentAPIVersion
		document[kindField] = kind
		documents = append(documents, document)
	}

	delete(values.apiServer, field)

	return documents, nil
}

func structuredAPIServerFieldTypeError(patchPath, field string, cause error) error {
	return fmt.Errorf(
		"migrate legacy API server patch %q field %q: %w",
		patchPath,
		field,
		cause,
	)
}

func (values *legacyAPIServerPatchValues) migrateAPIServerDocument(
	patchPath string,
) (map[string]any, error) {
	if extraArgs, found := mapValue(values.apiServer, "extraArgs"); found {
		removeEmptyMap(values.apiServer, "extraArgs", extraArgs)
	}

	if len(values.apiServer) == 0 {
		return map[string]any{}, nil
	}

	document := map[string]any{
		apiVersionField: multiDocumentAPIVersion,
		kindField:       "KubeAPIServerConfig",
	}

	for field, value := range values.apiServer {
		newField, supported := multiDocumentAPIServerFieldName(field)
		if !supported {
			return nil, fmt.Errorf(
				"migrate legacy API server patch %q field %q: %w",
				patchPath,
				field,
				errLegacyUnsupportedAPIServerField,
			)
		}

		document[newField] = value
	}

	return document, nil
}

func multiDocumentAPIServerFieldName(field string) (string, bool) {
	switch field {
	case imageField, extraArgsField, "env", "resources":
		return field, true
	case "certSANs":
		return "certExtraSANs", true
	default:
		return "", false
	}
}

func (values *legacyAPIServerPatchValues) removeMigratedValues() {
	delete(values.cluster, "apiServer")
	removeEmptyMap(values.clusterDocument, "cluster", values.cluster)
}

func marshalMigratedKubernetesDocuments(
	patchPath string,
	legacyDocuments []map[string]any,
	apiServerDocument map[string]any,
	structuredDocuments []map[string]any,
	cniDeleteDocument []byte,
) ([]byte, error) {
	documents, err := marshalNonEmptyDocuments(legacyDocuments)
	if err != nil {
		return nil, fmt.Errorf("marshal migrated Kubernetes patch %q: %w", patchPath, err)
	}

	if len(cniDeleteDocument) > 0 {
		documents = append(documents, bytes.TrimSpace(cniDeleteDocument))
	}

	if len(apiServerDocument) > 0 {
		encoded, err := yaml.Marshal(apiServerDocument)
		if err != nil {
			return nil, fmt.Errorf("marshal migrated API server patch %q: %w", patchPath, err)
		}

		documents = append(documents, bytes.TrimSpace(encoded))
	}

	for _, document := range structuredDocuments {
		encoded, err := yaml.Marshal(document)
		if err != nil {
			return nil, fmt.Errorf(
				"marshal migrated structured API server patch %q: %w",
				patchPath,
				err,
			)
		}

		documents = append(documents, bytes.TrimSpace(encoded))
	}

	return append(bytes.Join(documents, []byte("\n---\n")), '\n'), nil
}

// marshalNonEmptyDocuments encodes each non-empty document as trimmed YAML,
// skipping documents a migration emptied.
func marshalNonEmptyDocuments(documents []map[string]any) ([][]byte, error) {
	encoded := make([][]byte, 0, len(documents))

	for _, document := range documents {
		if len(document) == 0 {
			continue
		}

		content, err := yaml.Marshal(document)
		if err != nil {
			return nil, fmt.Errorf("marshal document: %w", err)
		}

		encoded = append(encoded, bytes.TrimSpace(content))
	}

	return encoded, nil
}

func mapValue(parent map[string]any, key string) (map[string]any, bool) {
	value, found := parent[key]
	if !found {
		return nil, false
	}

	result, isMap := value.(map[string]any)

	return result, isMap
}

func popString(values map[string]any, key string) string {
	value, found := values[key]
	if !found {
		return ""
	}

	delete(values, key)

	result, _ := value.(string)

	return result
}

func removeEmptyMap(parent map[string]any, key string, value map[string]any) {
	if len(value) == 0 {
		delete(parent, key)
	}
}
