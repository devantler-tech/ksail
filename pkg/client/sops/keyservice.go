package sops

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/getsops/sops/v3/hcvault"
	"github.com/getsops/sops/v3/keyservice"
)

const (
	maxVaultTokenSize = 64 * 1024
	maxVaultPEMSize   = 4 * 1024 * 1024
	transitTimeout    = 30 * time.Second
)

var (
	errVaultAddress = errors.New("transit recipient must match the HTTPS endpoint in VAULT_ADDR")
	errVaultAgent   = errors.New("VAULT_AGENT_ADDR must match VAULT_ADDR for SOPS Transit")
	errVaultTLS     = errors.New("invalid CA certificates in VAULT_CACERT")
	errVaultKeyPair = errors.New(
		"VAULT_CLIENT_CERT and VAULT_CLIENT_KEY must be configured together",
	)
	errVaultPath  = errors.New("SOPS Transit recipient must name a valid engine and key")
	errVaultFile  = errors.New("vault file exceeds its read limit")
	errVaultToken = errors.New(
		"SOPS Transit needs a nonempty workload token from KSAIL_VAULT_TOKEN_FILE",
	)
)

// LocalKeyServices uses the pinned SOPS implementation for ordinary recipients.
// Transit requests use a token provisioned and renewed outside the CLI.
func LocalKeyServices() []keyservice.KeyServiceClient {
	return []keyservice.KeyServiceClient{keyservice.NewCustomLocalClient(workloadKeyService{})}
}

type workloadKeyService struct {
	keyservice.Server
}

func (service workloadKeyService) Encrypt(
	ctx context.Context,
	request *keyservice.EncryptRequest,
) (*keyservice.EncryptResponse, error) {
	recipient := request.GetKey().GetVaultKey()
	if recipient == nil {
		response, err := service.Server.Encrypt(ctx, request)
		if err != nil {
			return nil, fmt.Errorf("encrypt with the SOPS recipient: %w", err)
		}

		return response, nil
	}

	key, err := workloadTransitKey(recipient)
	if err != nil {
		return nil, err
	}

	err = key.EncryptContext(ctx, request.GetPlaintext())
	if err != nil {
		return nil, fmt.Errorf("encrypt with SOPS Transit: %w", err)
	}

	return &keyservice.EncryptResponse{Ciphertext: key.EncryptedDataKey()}, nil
}

func (service workloadKeyService) Decrypt(
	ctx context.Context,
	request *keyservice.DecryptRequest,
) (*keyservice.DecryptResponse, error) {
	recipient := request.GetKey().GetVaultKey()
	if recipient == nil {
		response, err := service.Server.Decrypt(ctx, request)
		if err != nil {
			return nil, fmt.Errorf("decrypt with the SOPS recipient: %w", err)
		}

		return response, nil
	}

	key, err := workloadTransitKey(recipient)
	if err != nil {
		return nil, err
	}

	key.SetEncryptedDataKey(request.GetCiphertext())

	plaintext, err := key.DecryptContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("decrypt with SOPS Transit: %w", err)
	}

	return &keyservice.DecryptResponse{Plaintext: plaintext}, nil
}

func workloadTransitKey(recipient *keyservice.VaultKey) (*hcvault.MasterKey, error) {
	address, err := trustedTransitAddress(recipient.GetVaultAddress())
	if err != nil {
		return nil, err
	}

	engine, keyName := recipient.GetEnginePath(), recipient.GetKeyName()
	if !validTransitPath(engine) || !validTransitPath(keyName) || strings.Contains(keyName, "/") {
		return nil, errVaultPath
	}

	httpClient, err := transitHTTPClient(address)
	if err != nil {
		return nil, err
	}

	token, err := readWorkloadToken()
	if err != nil {
		return nil, err
	}

	key := hcvault.NewMasterKey(address, engine, keyName)
	hcvault.Token(token).ApplyToMasterKey(key)
	hcvault.NewHTTPClient(httpClient).ApplyToMasterKey(key)

	return key, nil
}

func trustedTransitAddress(recipient string) (string, error) {
	configured := strings.TrimSuffix(os.Getenv("VAULT_ADDR"), "/")

	address, err := url.Parse(configured)
	if err != nil || address.Hostname() == "" || configured != "https://"+address.Host {
		return "", errVaultAddress
	}

	if strings.TrimSuffix(recipient, "/") != configured {
		return "", errVaultAddress
	}

	agent := strings.TrimSuffix(os.Getenv("VAULT_AGENT_ADDR"), "/")
	if agent != "" && agent != configured {
		return "", errVaultAgent
	}

	return configured, nil
}

func transitHTTPClient(origin string) (*http.Client, error) {
	config := &tls.Config{MinVersion: tls.VersionTLS12}

	if caPath := os.Getenv("VAULT_CACERT"); caPath != "" {
		pem, err := readVaultFile(caPath, maxVaultPEMSize)
		if err != nil {
			return nil, fmt.Errorf("read the Vault CA: %w", err)
		}

		config.RootCAs = x509.NewCertPool()
		if !config.RootCAs.AppendCertsFromPEM(pem) {
			return nil, errVaultTLS
		}
	}

	certPath, keyPath := os.Getenv("VAULT_CLIENT_CERT"), os.Getenv("VAULT_CLIENT_KEY")
	if certPath != "" || keyPath != "" {
		certificate, err := readVaultClientCertificate(certPath, keyPath)
		if err != nil {
			return nil, err
		}

		config.Certificates = []tls.Certificate{certificate}
	}

	transport := &http.Transport{
		Proxy:             http.ProxyFromEnvironment,
		TLSClientConfig:   config,
		DisableKeepAlives: true,
	}

	return &http.Client{
		Transport: transitTransport{origin: origin, transport: transport},
		Timeout:   transitTimeout,
	}, nil
}

func readVaultClientCertificate(certPath, keyPath string) (tls.Certificate, error) {
	if certPath == "" || keyPath == "" {
		return tls.Certificate{}, errVaultKeyPair
	}

	certPEM, err := readVaultFile(certPath, maxVaultPEMSize)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("read VAULT_CLIENT_CERT: %w", err)
	}

	keyPEM, err := readVaultFile(keyPath, maxVaultPEMSize)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("read VAULT_CLIENT_KEY: %w", err)
	}

	certificate, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("load VAULT_CLIENT_CERT and VAULT_CLIENT_KEY: %w", err)
	}

	return certificate, nil
}

func validTransitPath(value string) bool {
	if value == "" || path.Clean(value) != value || strings.HasPrefix(value, "/") {
		return false
	}

	for component := range strings.SplitSeq(value, "/") {
		if component == "." || component == ".." || url.PathEscape(component) != component {
			return false
		}
	}

	return true
}

func readWorkloadToken() (string, error) {
	filePath := os.Getenv("KSAIL_VAULT_TOKEN_FILE")
	if filePath == "" {
		return "", errVaultToken
	}

	contents, err := readVaultFile(filePath, maxVaultTokenSize)
	if err != nil {
		return "", fmt.Errorf("read the Vault workload token file: %w", err)
	}

	token := strings.TrimSpace(string(contents))
	if token == "" || strings.ContainsAny(token, "\r\n") {
		return "", errVaultToken
	}

	return token, nil
}

func readVaultFile(filePath string, limit int64) ([]byte, error) {
	root, err := os.OpenRoot(filepath.Dir(filePath))
	if err != nil {
		return nil, fmt.Errorf("open the Vault file directory: %w", err)
	}

	file, err := root.Open(filepath.Base(filePath))
	if err != nil {
		return nil, fmt.Errorf("open the Vault file: %w", errors.Join(err, root.Close()))
	}

	data, err := io.ReadAll(io.LimitReader(file, limit+1))

	err = errors.Join(err, file.Close(), root.Close())
	if err != nil {
		return nil, fmt.Errorf("read the Vault file: %w", err)
	}

	if int64(len(data)) > limit {
		return nil, errVaultFile
	}

	return data, nil
}

type transitTransport struct {
	origin    string
	transport http.RoundTripper
}

func (transport transitTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Scheme+"://"+request.URL.Host != transport.origin || request.URL.User != nil {
		return nil, errVaultAddress
	}

	response, err := transport.transport.RoundTrip(request)
	if err != nil {
		return nil, fmt.Errorf("connect to the configured Vault endpoint: %w", err)
	}

	return response, nil
}
