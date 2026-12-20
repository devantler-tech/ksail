package cipher_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/workload/cipher"
)

func TestHybridAgeWithMatchingCreationRule(t *testing.T) {
	identity, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	t.Setenv("SOPS_CONFIG", "")
	t.Setenv("SOPS_AGE_KEY", identity.String())

	path := filepath.Join(root, "fixture.enc.yaml")
	writeCipherFixture(t, path, "public: status\nprivate: fixture-value\n")
	writeCipherFixture(t, filepath.Join(root, ".sops.yaml"), fmt.Sprintf(`creation_rules:
  - path_regex: ^fixture\.enc\.yaml$
    encrypted_regex: ^private$
    age: %s
  - path_regex: .*
    age: this-rule-must-not-be-used
`, identity.Recipient().String()))

	requireCipherRun(t, "encrypt", path)

	ciphertext, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}

	if bytes.Contains(ciphertext, []byte("fixture-value")) ||
		!bytes.Contains(ciphertext, []byte("public: status")) {
		t.Fatal("encryption did not apply the matched creation rule")
	}

	plain, err := runCipherFixture("decrypt", path)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(plain, "private: fixture-value") {
		t.Fatal("the generated hybrid Age identity could not restore the fixture")
	}
}

func TestEncryptAppliesDefaultUnencryptedSuffix(t *testing.T) {
	const plain = "label_unencrypted: visible\nprivate: fixture-value\n"

	identity, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	path := filepath.Join(root, "fixture.enc.yaml")
	writeCipherFixture(t, path, plain)
	writeCipherFixture(t, filepath.Join(root, ".sops.yaml"), fmt.Sprintf(
		"creation_rules:\n  - age: %s\n", identity.Recipient(),
	))

	t.Setenv("SOPS_CONFIG", "")
	t.Setenv("SOPS_AGE_KEY", identity.String())
	requireCipherRun(t, "encrypt", path)

	ciphertext, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Contains(ciphertext, []byte("label_unencrypted: visible")) ||
		bytes.Contains(ciphertext, []byte("fixture-value")) {
		t.Fatal("encryption did not apply the default SOPS suffix")
	}

	if requireCipherRun(t, "decrypt", path) != plain {
		t.Fatal("SOPS could not decrypt the file using the default suffix")
	}
}

func TestTransitReadsRenewedWorkloadToken(t *testing.T) {
	const plain = "private: fixture-value\n"

	server := transitFixture()

	server.StartTLS()
	defer server.Close()

	path, tokenFile := configureTransitFixture(t, server, plain)
	requireCipherRun(t, "encrypt", path)

	renewedFile := filepath.Join(filepath.Dir(tokenFile), "replacement")
	writeCipherFixture(t, renewedFile, renewedFixtureToken+"\n")

	err := os.Rename(renewedFile, tokenFile)
	if err != nil {
		t.Fatal(err)
	}

	if requireCipherRun(t, "decrypt", path) != plain {
		t.Fatal("the renewed workload token did not restore the fixture")
	}

	t.Setenv("VAULT_AGENT_ADDR", "https://different-vault.invalid")
	requireTransitRefusal(t, path, "VAULT_AGENT_ADDR")
	t.Setenv("VAULT_AGENT_ADDR", "")

	t.Setenv("KSAIL_VAULT_TOKEN_FILE", "")
	requireTransitRefusal(t, path, "KSAIL_VAULT_TOKEN_FILE")

	t.Setenv("KSAIL_VAULT_TOKEN_FILE", tokenFile)
	t.Setenv("VAULT_ADDR", "https://different-vault.invalid")
	requireTransitRefusal(t, path, "VAULT_ADDR")
}

func TestTransitPresentsConfiguredClientCertificate(t *testing.T) {
	pool, certificate, key := transitClientCertificate(t)
	server := transitFixture()
	server.TLS = &tls.Config{
		MinVersion: tls.VersionTLS12,
		ClientAuth: tls.RequireAndVerifyClientCert,
		ClientCAs:  pool,
	}

	server.StartTLS()
	defer server.Close()

	path, tokenFile := configureTransitFixture(t, server, "private: fixture-value\n")

	_, err := runCipherFixture("encrypt", path)
	if err == nil {
		t.Fatal("encryption succeeded without the required client certificate")
	}

	t.Setenv("VAULT_CLIENT_CERT", certificate)

	_, err = runCipherFixture("encrypt", path)
	if err == nil || !strings.Contains(err.Error(), "VAULT_CLIENT_KEY") {
		t.Fatal("encryption did not reject the incomplete client certificate settings")
	}

	t.Setenv("VAULT_CLIENT_KEY", key)
	requireCipherRun(t, "encrypt", path)
	writeCipherFixture(t, tokenFile, renewedFixtureToken+"\n")

	if requireCipherRun(t, "decrypt", path) != "private: fixture-value\n" {
		t.Fatal("the mutual TLS endpoint could not restore the fixture")
	}
}

func transitClientCertificate(t *testing.T) (*x509.CertPool, string, string) {
	t.Helper()

	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}

	certificate, err := x509.CreateCertificate(
		rand.Reader,
		template,
		template,
		publicKey,
		privateKey,
	)
	if err != nil {
		t.Fatal(err)
	}

	key, err := x509.MarshalPKCS8PrivateKey(privateKey)
	if err != nil {
		t.Fatal(err)
	}

	certificatePEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate})
	pool := x509.NewCertPool()

	if !pool.AppendCertsFromPEM(certificatePEM) {
		t.Fatal("could not trust the fixture client certificate")
	}

	root := t.TempDir()
	certPath, keyPath := filepath.Join(root, "client.pem"), filepath.Join(root, "client-key.pem")
	writeCipherFixture(t, certPath, string(certificatePEM))
	writeCipherFixture(
		t,
		keyPath,
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key})),
	)

	return pool, certPath, keyPath
}

func TestEditCreatesAFileUsingItsSOPSCreationRule(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fixture editor is a POSIX shell script")
	}

	identity, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	path := filepath.Join(root, "fixture.enc.yaml")

	fixtureEditor, err := filepath.Abs("testdata/edit-fixture.sh")
	if err != nil {
		t.Fatal(err)
	}

	writeCipherFixture(t, filepath.Join(root, ".sops.yaml"), fmt.Sprintf(
		"creation_rules:\n  - encrypted_regex: ^private$\n    age: %s\n", identity.Recipient(),
	))

	t.Setenv("SOPS_CONFIG", "")
	t.Setenv("SOPS_AGE_KEY", identity.String())
	t.Setenv("SOPS_EDITOR", fixtureEditor)
	requireCipherRun(t, "edit", path)

	ciphertext, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}

	if bytes.Contains(ciphertext, []byte("fixture-value")) ||
		!bytes.Contains(ciphertext, []byte("public: status")) {
		t.Fatal("editing a new file did not apply the creation rule")
	}

	if !strings.Contains(requireCipherRun(t, "decrypt", path), "private: fixture-value") {
		t.Fatal("the creation rule recipient could not restore the edited file")
	}
}

const (
	initialFixtureToken = "initial-fixture-token"
	renewedFixtureToken = "renewed-fixture-token"
)

func transitFixture() *httptest.Server {
	const transitCiphertext = "vault:v1:fixture"

	var dataKey atomic.Value

	return httptest.NewUnstartedServer(
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			var payload map[string]string

			err := json.NewDecoder(request.Body).Decode(&payload)
			if err != nil {
				http.Error(writer, "invalid fixture request", http.StatusBadRequest)

				return
			}

			switch request.URL.Path {
			case "/v1/fixture/encrypt/canary":
				if request.Header.Get("X-Vault-Token") != initialFixtureToken ||
					payload["plaintext"] == "" {
					http.Error(
						writer,
						"unexpected encryption credential or data",
						http.StatusForbidden,
					)

					return
				}

				dataKey.Store(payload["plaintext"])

				_, _ = fmt.Fprintf(writer, `{"data":{"ciphertext":%q}}`, transitCiphertext)
			case "/v1/fixture/decrypt/canary":
				expectedKey, ok := dataKey.Load().(string)
				if !ok || request.Header.Get("X-Vault-Token") != renewedFixtureToken ||
					payload["ciphertext"] != transitCiphertext {
					http.Error(
						writer,
						"unexpected decryption credential or data",
						http.StatusForbidden,
					)

					return
				}

				_, _ = fmt.Fprintf(writer, `{"data":{"plaintext":%q}}`, expectedKey)
			default:
				http.NotFound(writer, request)
			}
		}),
	)
}

func configureTransitFixture(
	t *testing.T,
	server *httptest.Server,
	plaintext string,
) (string, string) {
	t.Helper()

	root := t.TempDir()
	anchor := filepath.Join(root, "ca.pem")
	trustedCertificate := pem.EncodeToMemory(
		&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw},
	)
	writeCipherFixture(t, anchor, string(trustedCertificate))

	tokenFile := filepath.Join(root, "token")
	writeCipherFixture(t, tokenFile, initialFixtureToken+"\n")

	t.Setenv("SOPS_CONFIG", "")
	t.Setenv("SOPS_HC_VAULT_ALLOWLIST", server.URL)
	t.Setenv("VAULT_ADDR", server.URL)
	t.Setenv("VAULT_AGENT_ADDR", "")
	t.Setenv("VAULT_CACERT", anchor)
	t.Setenv("VAULT_CLIENT_CERT", "")
	t.Setenv("VAULT_CLIENT_KEY", "")
	t.Setenv("VAULT_SKIP_VERIFY", "false")
	t.Setenv("VAULT_TOKEN", "ambient-token-must-not-be-used")
	t.Setenv("KSAIL_VAULT_TOKEN_FILE", tokenFile)

	path := filepath.Join(root, "fixture.enc.yaml")
	writeCipherFixture(t, path, plaintext)
	writeCipherFixture(t, filepath.Join(root, ".sops.yaml"), fmt.Sprintf(
		"creation_rules:\n  - hc_vault_transit_uri: %s/v1/fixture/keys/canary\n", server.URL,
	))

	return path, tokenFile
}

func requireCipherRun(t *testing.T, operation, path string) string {
	t.Helper()

	actual, err := runCipherFixture(operation, path)
	if err != nil {
		t.Fatal(err)
	}

	return actual
}

func requireTransitRefusal(t *testing.T, path, setting string) {
	t.Helper()

	_, err := runCipherFixture("decrypt", path)
	if err == nil || !strings.Contains(err.Error(), setting) {
		t.Fatalf("decryption must refuse an invalid %s setting", setting)
	}
}

func writeCipherFixture(t *testing.T, path, content string) {
	t.Helper()

	err := os.WriteFile(path, []byte(content), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func runCipherFixture(operation, path string) (string, error) {
	var out bytes.Buffer

	command := cipher.NewCipherCmd()
	command.SetOut(&out)
	command.SetErr(&out)
	command.SetArgs([]string{operation, path})

	err := command.Execute()

	return out.String(), err
}
