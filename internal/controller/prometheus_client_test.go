package controller

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	inferencev1alpha1 "github.com/surajm20061998/LLM_Inference_Control_Plane/api/v1alpha1"
	"github.com/surajm20061998/LLM_Inference_Control_Plane/internal/analysis"
)

const (
	promTestNamespace = "inference"
	promTestSecret    = "prometheus-client"
	promTestTokenKey  = "token"
	promTestCAKey     = "ca.crt"
	promTestResponse  = `{"status":"success","data":{"resultType":"vector","result":[{"value":[1,"8"]}]}}`
)

func promTestRef(key string) corev1.SecretKeySelector {
	return corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: promTestSecret}, Key: key}
}

func promTestCA(server *httptest.Server) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
}

func TestPrometheusProviderRotatesBearerForRolloutAndAutoscaling(t *testing.T) {
	t.Parallel()
	var wanted atomic.Value
	wanted.Store("Bearer first-token")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if got := req.Header.Get("Authorization"); got != wanted.Load().(string) {
			// Deliberately echo credentials in a body that looks like a valid result.
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = fmt.Fprintln(w, promTestResponse, got)
			return
		}
		_, _ = fmt.Fprint(w, promTestResponse)
	}))
	t.Cleanup(server.Close)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: promTestSecret, Namespace: promTestNamespace},
		Data:       map[string][]byte{promTestTokenKey: []byte("first-token"), promTestCAKey: promTestCA(server)},
	}
	kube := fake.NewClientBuilder().WithObjects(secret).Build()
	reconciler := &ModelDeploymentReconciler{APIReader: kube}
	ca := promTestRef(promTestCAKey)
	spec := inferencev1alpha1.AnalysisProviderSpec{
		Address:       server.URL,
		Authorization: &inferencev1alpha1.PrometheusAuthorization{CredentialsSecretRef: promTestRef(promTestTokenKey)},
		TLSConfig:     &inferencev1alpha1.PrometheusTLSConfig{CASecretRef: &ca},
	}
	md := &inferencev1alpha1.ModelDeployment{ObjectMeta: metav1.ObjectMeta{Namespace: promTestNamespace}}
	md.Spec.Rollout.Canary = &inferencev1alpha1.CanarySpec{Analysis: inferencev1alpha1.AnalysisSpec{Provider: spec}}
	md.Spec.Autoscaling = &inferencev1alpha1.AutoscalingSpec{Provider: spec}

	first := reconciler.providerFor(md)
	checkPrometheusQuery(t, first)
	updated := &corev1.Secret{}
	if err := kube.Get(t.Context(), client.ObjectKeyFromObject(secret), updated); err != nil {
		t.Fatal(err)
	}
	updated.Data[promTestTokenKey] = []byte("rotated-token")
	if err := kube.Update(t.Context(), updated); err != nil {
		t.Fatal(err)
	}
	wanted.Store("Bearer rotated-token")
	if _, err := first.Query(t.Context(), "up"); err == nil ||
		!strings.Contains(err.Error(), "HTTP 401") || strings.Contains(err.Error(), "first-token") {
		t.Fatalf("expected a redacted authentication error, got %v", err)
	}
	checkPrometheusQuery(t, reconciler.autoscalingProviderFor(md))
	checkPrometheusQuery(t, reconciler.providerFor(md))

	if err := kube.Delete(t.Context(), updated); err != nil {
		t.Fatal(err)
	}
	if _, err := reconciler.providerFor(md).Query(t.Context(), "up"); err == nil ||
		!strings.Contains(err.Error(), "could not read metric provider Secret") {
		t.Fatalf("expected the deleted Secret to stop queries, got %v", err)
	}
}

func TestPrometheusProviderBasicAuthOverMutualTLS(t *testing.T) {
	t.Parallel()
	clientPEM, keyPEM := promTestClientCertificate(t)
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(clientPEM) {
		t.Fatal("could not load generated client certificate")
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		username, password, ok := req.BasicAuth()
		if !ok || username != "viewer" || password != "private:password" || len(req.TLS.VerifiedChains) != 1 {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = fmt.Fprint(w, promTestResponse)
	}))
	server.TLS = &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: roots, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	t.Cleanup(server.Close)
	kube := fake.NewClientBuilder().WithObjects(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: promTestSecret, Namespace: promTestNamespace},
		Data: map[string][]byte{
			"username": []byte("viewer"), "password": []byte("private:password"),
			promTestCAKey: promTestCA(server), "tls.crt": clientPEM, "tls.key": keyPEM,
		},
	}).Build()
	reconciler := &ModelDeploymentReconciler{APIReader: kube}
	ca, cert, key := promTestRef(promTestCAKey), promTestRef("tls.crt"), promTestRef("tls.key")
	spec := inferencev1alpha1.AnalysisProviderSpec{
		Address: server.URL,
		BasicAuth: &inferencev1alpha1.PrometheusBasicAuth{
			UsernameSecretRef: promTestRef("username"),
			PasswordSecretRef: promTestRef("password"),
		},
		TLSConfig: &inferencev1alpha1.PrometheusTLSConfig{CASecretRef: &ca, CertSecretRef: &cert, KeySecretRef: &key},
	}
	checkPrometheusQuery(t, reconciler.prometheusProvider(promTestNamespace, spec, time.Second))

	spec.TLSConfig.ServerName = "wrong.example"
	if _, err := reconciler.prometheusProvider(promTestNamespace, spec, time.Second).Query(t.Context(), "up"); err == nil {
		t.Fatal("TLS query unexpectedly succeeded with the wrong server name")
	}
	spec.TLSConfig.ServerName = ""
	spec.TLSConfig.CASecretRef = nil
	if _, err := reconciler.prometheusProvider(promTestNamespace, spec, time.Second).Query(t.Context(), "up"); err == nil {
		t.Fatal("TLS query unexpectedly succeeded without a trusted CA")
	}
}

func TestPrometheusProviderRejectsRedirectAndHTTP(t *testing.T) {
	t.Parallel()
	var redirected atomic.Bool
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirected.Store(true)
		_, _ = fmt.Fprint(w, promTestResponse)
	}))
	t.Cleanup(target.Close)
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, target.URL, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(origin.Close)
	kube := fake.NewClientBuilder().WithObjects(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: promTestSecret, Namespace: promTestNamespace},
		Data:       map[string][]byte{promTestTokenKey: []byte("redirect-token"), promTestCAKey: promTestCA(origin)},
	}).Build()
	reconciler := &ModelDeploymentReconciler{APIReader: kube}
	ca := promTestRef(promTestCAKey)
	spec := inferencev1alpha1.AnalysisProviderSpec{
		Address:       origin.URL,
		Authorization: &inferencev1alpha1.PrometheusAuthorization{CredentialsSecretRef: promTestRef(promTestTokenKey)},
		TLSConfig:     &inferencev1alpha1.PrometheusTLSConfig{CASecretRef: &ca},
	}
	if _, err := reconciler.prometheusProvider(promTestNamespace, spec, time.Second).Query(t.Context(), "up"); err == nil ||
		!strings.Contains(err.Error(), "HTTP 307") || redirected.Load() {
		t.Fatalf("expected the authenticated query to reject the redirect, got %v", err)
	}
	spec.Address = strings.Replace(spec.Address, "https://", "http://", 1)
	if _, err := reconciler.prometheusProvider(promTestNamespace, spec, time.Second).Query(t.Context(), "up"); err == nil ||
		!strings.Contains(err.Error(), "require HTTPS") {
		t.Fatalf("expected refusal to send credentials over HTTP, got %v", err)
	}
}

func checkPrometheusQuery(t *testing.T, provider analysis.Provider) {
	t.Helper()
	sample, err := provider.Query(t.Context(), "up")
	if err != nil || sample.Count != 1 || sample.Value != 8 {
		t.Fatalf("expected a verified query result, got %+v, %v", sample, err)
	}
}

func promTestClientCertificate(t *testing.T) (certPEM, keyPEM []byte) {
	t.Helper()
	key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x5a}, ed25519.SeedSize))
	now := time.Now()
	cert := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(time.Hour),
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
}
