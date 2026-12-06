/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package e2e

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"sigs.k8s.io/yaml"
)

// webhookCerts returns a PEM CA and a server certificate/key signed by it for
// the given DNS names. The e2e generates its own instead of depending on
// cert-manager, so the webhook is exercised over real TLS with no external
// install. Production uses cert-manager (config/certmanager).
func webhookCerts(dnsNames ...string) (caPEM, certPEM, keyPEM []byte, err error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, nil, err
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "amphora-e2e-ca"},
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, nil, nil, err
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return nil, nil, nil, err
	}

	srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, nil, err
	}
	srvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: dnsNames[0]},
		DNSNames:     dnsNames,
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, caCert, &srvKey.PublicKey, caKey)
	if err != nil {
		return nil, nil, nil, err
	}
	keyDER, err := x509.MarshalECPrivateKey(srvKey)
	if err != nil {
		return nil, nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: pemTypeCertificate, Bytes: caDER}),
		pem.EncodeToMemory(&pem.Block{Type: pemTypeCertificate, Bytes: srvDER}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), nil
}

// webhookConfigFor renders the webhook configurations as shipped
// (`kustomize build config/webhook`: the controller-gen output plus the pod
// gate's namespaceSelector) for the e2e cluster: it points every webhook at
// serviceName in namespace and trusts caPEM. Testing the generated and
// patched files, not a hand copy, keeps the paths, selectors and failure
// policy honest.
func webhookConfigFor(rendered []byte, serviceName, namespace string, caPEM []byte) (string, error) {
	var out []string
	for _, doc := range strings.Split(string(rendered), "\n---\n") {
		var cfg map[string]any
		if err := yaml.Unmarshal([]byte(doc), &cfg); err != nil {
			return "", err
		}
		if k, _ := cfg["kind"].(string); !strings.HasSuffix(k, "WebhookConfiguration") {
			continue // the Service the webhooks point at
		}
		hooks, ok := cfg["webhooks"].([]any)
		if !ok || len(hooks) == 0 {
			return "", fmt.Errorf("%v has no webhooks", cfg["metadata"])
		}
		for _, h := range hooks {
			cc := h.(map[string]any)["clientConfig"].(map[string]any)
			svc := cc["service"].(map[string]any)
			svc["name"] = serviceName
			svc["namespace"] = namespace
			cc["caBundle"] = base64.StdEncoding.EncodeToString(caPEM)
		}
		b, err := yaml.Marshal(cfg)
		if err != nil {
			return "", err
		}
		out = append(out, string(b))
	}
	if len(out) == 0 {
		return "", errors.New("no webhook configurations rendered")
	}
	return strings.Join(out, "---\n"), nil
}
