package controller

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/lru"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inferencev1alpha1 "github.com/surajm20061998/LLM_Inference_Control_Plane/api/v1alpha1"
	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/analysis"
)

type prometheusClientCache struct {
	mu      sync.Mutex
	clients *lru.Cache
}

type cachedPrometheusClient struct {
	secretVersion string
	client        *http.Client
}

// securedPrometheusError carries a credential-safe diagnostic into the metric
// scope condition without exposing messages from arbitrary provider responses.
type securedPrometheusError struct{ error }

// prometheusProvider resolves credentials on the first query of each decision
// pass. Queries within that pass use one credential snapshot. The next pass
// reads Secrets again, so rotation or revoked access takes effect without a
// controller restart. Unsecured in-cluster endpoints need no Secret reads.
func (r *ModelDeploymentReconciler) prometheusProvider(
	namespace string, spec inferencev1alpha1.AnalysisProviderSpec, timeout time.Duration,
) analysis.Provider {
	provider := &analysis.PrometheusProvider{Address: spec.Address, Timeout: timeout}
	if spec.Authorization == nil && spec.BasicAuth == nil && spec.TLSConfig == nil {
		if spec.Address == "" {
			return nil
		}
		return provider
	}

	provider.RedactResponseErrors = true
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	var once sync.Once
	var err error
	return analysis.ProviderFunc(func(ctx context.Context, query string) (analysis.Sample, error) {
		queryCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		once.Do(func() {
			provider.Client, err = r.prometheusClients.resolve(queryCtx, r.reader(), namespace, spec)
		})
		if err != nil {
			return analysis.Sample{}, securedPrometheusError{err}
		}
		sample, queryErr := provider.Query(queryCtx, query)
		if queryErr != nil {
			return analysis.Sample{}, securedPrometheusError{queryErr}
		}
		return sample, nil
	})
}

func (c *prometheusClientCache) resolve(ctx context.Context, reader client.Reader, namespace string,
	spec inferencev1alpha1.AnalysisProviderSpec,
) (*http.Client, error) {
	endpoint, err := analysis.ParsePrometheusAddress(spec.Address)
	if err != nil {
		return nil, err
	}
	if endpoint.Scheme != "https" {
		return nil, errors.New("metric provider authentication and TLS configuration require HTTPS")
	}

	secrets := prometheusSecrets{reader: reader, namespace: namespace, objects: make(map[string]*corev1.Secret)}
	get := func(ref *corev1.SecretKeySelector) ([]byte, error) { return secrets.get(ctx, ref) }
	auth, err := prometheusAuthHeader(spec, get)
	if err != nil {
		return nil, err
	}

	config, err := json.Marshal(spec)
	if err != nil {
		return nil, errors.New("could not encode metric provider configuration")
	}
	key := types.NamespacedName{Namespace: namespace, Name: string(config)}
	// Read all TLS Secret versions before consulting the cache. A cache hit
	// avoids rebuilding the cert pool and the HTTP transport.
	tlsInputs, err := readPrometheusTLS(spec.TLSConfig, get)
	if err != nil {
		return nil, err
	}
	return c.clientFor(key, strings.Join(secrets.versions, ","), tlsInputs, auth)
}

type prometheusSecrets struct {
	reader    client.Reader
	namespace string
	objects   map[string]*corev1.Secret
	versions  []string
}

func (s *prometheusSecrets) get(ctx context.Context, ref *corev1.SecretKeySelector) ([]byte, error) {
	if ref == nil || ref.Name == "" || ref.Key == "" || s.namespace == "" {
		return nil, errors.New("metric provider Secret reference requires a name and key in the deployment namespace")
	}
	secret, found := s.objects[ref.Name]
	if !found {
		secret = &corev1.Secret{}
		if err := s.reader.Get(ctx, types.NamespacedName{Namespace: s.namespace, Name: ref.Name}, secret); err != nil {
			return nil, fmt.Errorf("could not read metric provider Secret %q in the deployment namespace; check its name and get permission", ref.Name)
		}
		s.objects[ref.Name] = secret
		s.versions = append(s.versions, string(secret.UID)+"/"+secret.ResourceVersion)
	}
	data := secret.Data[ref.Key]
	if len(data) == 0 {
		return nil, fmt.Errorf("metric provider Secret %q has a missing or empty key %q", ref.Name, ref.Key)
	}
	return data, nil
}

type prometheusSecretGetter func(*corev1.SecretKeySelector) ([]byte, error)

func prometheusAuthHeader(spec inferencev1alpha1.AnalysisProviderSpec, get prometheusSecretGetter) (string, error) {
	if spec.Authorization != nil {
		if spec.BasicAuth != nil {
			return "", errors.New("metric provider bearer and basic authentication are mutually exclusive")
		}
		token, err := get(&spec.Authorization.CredentialsSecretRef)
		if err != nil {
			return "", err
		}
		if strings.ContainsFunc(string(token), func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
			return "", errors.New("metric provider bearer token contains whitespace or control characters")
		}
		return "Bearer " + string(token), nil
	}
	if spec.BasicAuth == nil {
		return "", nil
	}
	username, err := get(&spec.BasicAuth.UsernameSecretRef)
	if err != nil {
		return "", err
	}
	if strings.ContainsRune(string(username), ':') {
		return "", errors.New("metric provider basic authentication username contains a colon")
	}
	password, err := get(&spec.BasicAuth.PasswordSecretRef)
	if err != nil {
		return "", err
	}
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(string(username)+":"+string(password))), nil
}

type prometheusTLSInputs struct {
	serverName string
	ca         []byte
	cert       []byte
	key        []byte
}

func readPrometheusTLS(spec *inferencev1alpha1.PrometheusTLSConfig, get prometheusSecretGetter) (prometheusTLSInputs, error) {
	if spec == nil {
		return prometheusTLSInputs{}, nil
	}
	inputs := prometheusTLSInputs{serverName: spec.ServerName}
	if (spec.CertSecretRef == nil) != (spec.KeySecretRef == nil) {
		return inputs, errors.New("metric provider TLS client certificate and private key must be configured together")
	}
	for _, item := range []struct {
		ref *corev1.SecretKeySelector
		dst *[]byte
	}{
		{spec.CASecretRef, &inputs.ca}, {spec.CertSecretRef, &inputs.cert}, {spec.KeySecretRef, &inputs.key},
	} {
		if item.ref != nil {
			value, err := get(item.ref)
			if err != nil {
				return inputs, err
			}
			*item.dst = value
		}
	}
	return inputs, nil
}

func (i prometheusTLSInputs) config() (*tls.Config, error) {
	config := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: i.serverName}
	if len(i.ca) > 0 {
		config.RootCAs = x509.NewCertPool()
		if !config.RootCAs.AppendCertsFromPEM(i.ca) {
			return nil, errors.New("metric provider TLS CA Secret does not contain a PEM certificate")
		}
	}
	if len(i.cert) > 0 {
		cert, err := tls.X509KeyPair(i.cert, i.key)
		if err != nil {
			return nil, errors.New("metric provider TLS client certificate or key is invalid")
		}
		config.Certificates = []tls.Certificate{cert}
	}
	return config, nil
}

func (c *prometheusClientCache) clientFor(key types.NamespacedName, versions string,
	inputs prometheusTLSInputs, auth string,
) (*http.Client, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.clients == nil {
		c.clients = lru.NewWithEvictionFunc(64, func(_ lru.Key, value any) {
			value.(cachedPrometheusClient).client.CloseIdleConnections()
		})
	}
	if cached, found := c.clients.Get(key); found {
		entry := cached.(cachedPrometheusClient)
		if entry.secretVersion == versions {
			return entry.client, nil
		}
		c.clients.Remove(key)
	}
	tlsConfig, err := inputs.config()
	if err != nil {
		return nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.TLSClientConfig = tlsConfig
	httpClient := &http.Client{
		Transport: &prometheusTransport{Transport: transport, authorization: auth},
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	c.clients.Add(key, cachedPrometheusClient{secretVersion: versions, client: httpClient})
	return httpClient, nil
}

type prometheusTransport struct {
	*http.Transport
	authorization string
}

func (t *prometheusTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.authorization != "" {
		req = req.Clone(req.Context())
		req.Header.Set("Authorization", t.authorization)
	}
	return t.Transport.RoundTrip(req)
}
