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
	"github.com/openeverest/openeverest/v2/provider-runtime/controller"
	"github.com/openeverest/provider-percona-server-mongodb/definition/components"
	"github.com/openeverest/provider-percona-server-mongodb/internal/common"
	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
)

// defaultMongosSize is the number of mongos routers of a sharded instance
// whose proxy component asks for no replicas.
const defaultMongosSize int32 = 3

// defaultMongosResources are the resources of the mongos routers whose
// component sets none, v1's (see defaultEngineResources).
var defaultMongosResources = limits("1", "2Gi")

// mongosReplicas is the number of mongos routers a sharded instance asks for.
func mongosReplicas(c *controller.Context) int32 {
	if replicas := c.Instance().Spec.Components[common.ComponentProxy].Replicas; replicas != nil {
		return *replicas
	}
	return defaultMongosSize
}

// configureMongos configures the mongos (proxy) component for sharded clusters.
func configureMongos(c *controller.Context) (*psmdbv1.MongosSpec, error) {
	in := c.Instance()
	spec := in.Spec
	proxy := spec.Components[common.ComponentProxy]

	// The engine configuration file is the conventional `configuration`
	// property inside the component's parameters.
	var proxyParams components.MongosParameters
	_ = c.TryDecodeComponentParameters(proxy, &proxyParams)
	config := proxyParams.Configuration

	mongosSpec := &psmdbv1.MongosSpec{
		Size: mongosReplicas(c),
		MultiAZ: psmdbv1.MultiAZ{
			Resources: mongodResources(resourcesOrDefault(proxy.Resources, defaultMongosResources)),
		},
	}

	if config != "" {
		mongosSpec.Configuration = psmdbv1.MongoConfiguration(config)
	}

	// Configure service exposure
	mongosSpec.Expose = psmdbv1.MongosExpose{Expose: configureExpose(proxy.Service)}

	return mongosSpec, nil
}
