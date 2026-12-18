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

// Package gateway installs amphora in gateway mode from the manifests that
// ship in config/ (config/samples/gateway and config/gateway/<gateway>) on a
// throwaway kind cluster with a real cert-manager and an inference gateway
// ($GATEWAY: istio, the default, or agentgateway), and checks the whole path:
// the access check, the serving labels, and a gradual rollout through the
// gateway.
package gateway

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestGateway(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "gateway suite (shipped manifests + "+gatewayKind()+" inference gateway)")
}
