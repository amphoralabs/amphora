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

package gateway

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"golang.org/x/crypto/bcrypt"
)

// Dex, a real OpenID Connect provider, in the cluster: users sign in with a
// password (the resource owner password grant) and get an ID token whose
// "name" claim is their username, the tenant.
const (
	dexNS      = "dex"
	dexIssuer  = "https://dex.dex.svc:5556/dex"
	dexClient  = "amphora-gateway-test"
	dexSecret  = "dex-tls" // Dex's serving certificate, with the CA's ca.crt
	tokenClaim = "name"
	// tokenPort is the gateway listener that asks for no client certificate.
	tokenPort = "8443"
)

// gatekeeperOIDCPatch is a JSON patch giving amphora-gatekeeper Dex as its
// identity provider. Dex's certificate comes from amphora-ca, whose ca.crt
// the gatekeeper already mounts.
func gatekeeperOIDCPatch() string {
	var b strings.Builder
	for _, arg := range []string{"-oidc-issuer=" + dexIssuer, "-oidc-audience=" + dexClient,
		"-oidc-tenant-claim=" + tokenClaim, "-oidc-ca=/tls/ca.crt"} {
		_, _ = fmt.Fprintf(&b, "    - {op: add, path: /spec/template/spec/containers/0/args/-, value: %q}\n", arg)
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// dexUsers holds the random credentials setUpDex gave Dex.
type dexUsers struct {
	clientSecret string
	passwords    map[string]string
}

func randomSecret() string {
	GinkgoHelper()
	b := make([]byte, 18)
	_, err := rand.Read(b)
	Expect(err).NotTo(HaveOccurred())
	return base64.RawURLEncoding.EncodeToString(b)
}

// setUpDex runs Dex with one user per tenant, named after it, with random
// passwords (so the repository holds no credentials).
func setUpDex(tenants ...string) dexUsers {
	GinkgoHelper()
	users := dexUsers{clientSecret: randomSecret(), passwords: map[string]string{}}
	var static strings.Builder
	for _, t := range tenants {
		users.passwords[t] = randomSecret()
		hash, err := bcrypt.GenerateFromPassword([]byte(users.passwords[t]), bcrypt.DefaultCost) // Dex needs 10+
		Expect(err).NotTo(HaveOccurred())
		_, _ = fmt.Fprintf(&static, "- {email: %s@example.com, hash: %q, username: %s, userID: %s}\n", t, hash, t, t)
	}
	config := fmt.Sprintf(`issuer: %s
storage: {type: memory}
web: {https: 0.0.0.0:5556, tlsCert: /tls/tls.crt, tlsKey: /tls/tls.key}
oauth2: {passwordConnector: local, skipApprovalScreen: true}
enablePasswordDB: true
staticClients:
- {id: %s, name: amphora gateway test, secret: %s, redirectURIs: ["https://localhost/callback"]}
staticPasswords:
%s`, dexIssuer, dexClient, users.clientSecret, static.String())
	kubectl("create", "namespace", dexNS)
	kubectl("create", "secret", "generic", "dex-config", "-n", dexNS, "--from-literal=config.yaml="+config)
	Expect(apply("", testdata("dex.yaml"))).To(Succeed())
	kubectl("wait", "--for=condition=Ready", "certificate/"+dexSecret, "-n", dexNS, "--timeout=180s")
	kubectl("rollout", "status", "deployment/dex", "-n", dexNS, "--timeout=300s")
	return users
}

// token signs tenant in at Dex and returns its ID token.
func (u dexUsers) token(tenant string) string {
	GinkgoHelper()
	forms := []string{"grant_type=password", "scope=openid profile",
		"username=" + tenant + "@example.com", "password=" + u.passwords[tenant]}
	args := make([]string, 0, 13+2*len(forms))
	// Dex's Service may not route to it yet just after its rollout: retry, and
	// print why a request failed.
	args = append(args, "-sS", "-m", "10", "--retry", "10", "--retry-all-errors", "--retry-delay", "2",
		"--cacert", "/c/ca.crt", "-u", dexClient+":"+u.clientSecret)
	for _, form := range forms {
		args = append(args, "--data-urlencode", form)
	}
	out := curl("token-"+tenant, dexNS, dexSecret, append(args, dexIssuer+"/token"))
	var resp struct {
		IDToken string `json:"id_token"`
	}
	// Errors of attempts that were retried come first: the answer is the last line.
	lines := strings.Split(strings.TrimSpace(out), "\n")
	Expect(json.Unmarshal([]byte(lines[len(lines)-1]), &resp)).To(Succeed(), "Dex's answer: %s", out)
	Expect(resp.IDToken).NotTo(BeEmpty(), "Dex's answer: %s", out)
	return resp.IDToken
}

// requestWithToken sends n requests for team-a's model on the gateway's token port,
// with no client certificate and, when token is set, that bearer token, and
// returns how many got each status code.
func requestWithToken(name, token, path string, n int) map[string]int {
	GinkgoHelper()
	body, _ := json.Marshal(map[string]string{"model": model, "prompt": "hi"})
	args := make([]string, 0, 12+3*n)
	args = append(args, "-s", "-m", "10", "--cacert", "/c/ca.crt", "-H", "content-type: application/json",
		"-d", string(body), "-w", "%{http_code}\n")
	if token != "" {
		args = append(args, "-H", "Authorization: Bearer "+token)
	}
	for range n {
		args = append(args, "-o", "/dev/null",
			"https://"+gatewayService()+"."+gatewayNS+".svc:"+tokenPort+path) // -o is per URL
	}
	// Any caller's Secret: only its ca.crt (the gateway's CA) is used.
	return statusCodes(curl(name, gatewayNS, "caller-team-a", args))
}

// forged returns token with another token's signature.
func forged(token, other string) string {
	GinkgoHelper()
	parts, otherParts := strings.Split(token, "."), strings.Split(other, ".")
	Expect(parts).To(HaveLen(3))
	Expect(otherParts).To(HaveLen(3))
	return parts[0] + "." + parts[1] + "." + otherParts[2]
}
