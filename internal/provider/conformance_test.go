// Copyright (C) 2026 The OpenEverest Contributors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package provider

import (
	"testing"

	"github.com/openeverest/openeverest/v2/provider-runtime/conformance"
)

// hiddenNeedsReplicas covers the hidden members' fields: the harness sets one
// field at a time, and they apply only once hidden replicas are set
// (TestConfigureHidden covers them).
const hiddenNeedsReplicas = "applies only with spec.components.hidden.replicas set"

const sourceRangesNeedLoadBalancer = "applies only with serviceType LoadBalancer"

var unverifiable = map[string]string{
	// The harness sets one field at a time; the kind takes effect only
	// together with issuer.name (TestConfigureTLS covers it).
	"spec.parameters.tls.issuer.kind":                "applies only with issuer.name set",
	"spec.components.hidden.resources.limits.cpu":    hiddenNeedsReplicas,
	"spec.components.hidden.resources.limits.memory": hiddenNeedsReplicas,
	"spec.components.hidden.storage.size":            hiddenNeedsReplicas,
	"spec.components.hidden.storage.storageClass":    hiddenNeedsReplicas,

	// The harness sets one field at a time; source ranges apply only to a
	// LoadBalancer Service (TestConfigureExpose covers them).
	"spec.components.engine.service.loadBalancerService.sourceRanges": sourceRangesNeedLoadBalancer,
	"spec.components.proxy.service.loadBalancerService.sourceRanges":  sourceRangesNeedLoadBalancer,
}

func TestUISchemaIsReconciled(t *testing.T) {
	conformance.UISchemaIsReconciled(t, conformance.Config{
		Provider:     NewPSMDBProviderInterface(),
		Unverifiable: unverifiable,
	})
}

func TestSupportedFieldsAreReconciled(t *testing.T) {
	conformance.SupportedFieldsAreReconciled(t, conformance.Config{
		Provider:     NewPSMDBProviderInterface(),
		Unverifiable: unverifiable,
	})
}
