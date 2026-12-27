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

	"github.com/AlekSi/pointer"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"

	backupv1alpha1 "github.com/openeverest/openeverest/api/v2/backup/v1alpha1"
	commonv1alpha1 "github.com/openeverest/openeverest/api/v2/common/v1alpha1"
	corev1alpha1 "github.com/openeverest/openeverest/api/v2/core/v1alpha1"
	"github.com/openeverest/openeverest/provider-runtime/v2/controller/validationtest"

	"github.com/openeverest/provider-percona-server-mongodb/internal/common"
)

const (
	replicaSetFixture = "testdata/validate/replicaset.yaml"
	shardedFixture    = "testdata/validate/sharded.yaml"
)

// component applies mutate to the named component of the Instance.
func component(name string, mutate func(*corev1alpha1.ComponentSpec)) func(*corev1alpha1.Instance) {
	return func(in *corev1alpha1.Instance) {
		c := in.Spec.Components[name]
		mutate(&c)
		in.Spec.Components[name] = c
	}
}

// sizedOnly is a component that sets nothing but its storage size.
func sizedOnly(size string) corev1alpha1.ComponentSpec {
	return corev1alpha1.ComponentSpec{Storage: &corev1alpha1.Storage{Size: resource.MustParse(size)}}
}

// parameters sets the Instance's parameters to raw.
func parameters(raw string) func(*corev1alpha1.Instance) {
	return func(in *corev1alpha1.Instance) { in.Spec.Parameters = &runtime.RawExtension{Raw: []byte(raw)} }
}

// TestValidate runs the checks the runtime runs before every Sync: the
// schemas, supportedFields and catalog the provider publishes, then Validate.
func TestValidate(t *testing.T) {
	t.Parallel()
	v := validationtest.New(t, NewPSMDBProviderInterface(), providerSpecPath)

	tests := []struct {
		name    string
		fixture string
		mutate  func(*corev1alpha1.Instance)
		want    []string
	}{
		{name: "valid replica set", fixture: replicaSetFixture},
		{name: "valid sharded cluster", fixture: shardedFixture},
		{
			name:    "unknown storage reclaim policy",
			fixture: replicaSetFixture,
			mutate: component(common.ComponentEngine, func(c *corev1alpha1.ComponentSpec) {
				c.Parameters = &runtime.RawExtension{Raw: []byte(`{"storageReclaimPolicy":"Recycle"}`)}
			}),
			want: []string{"spec.components[engine].parameters.storageReclaimPolicy"},
		},
		{
			name:    "name too long",
			fixture: replicaSetFixture,
			mutate:  func(in *corev1alpha1.Instance) { in.Name = "orders-for-the-eu-region" },
			want:    []string{"metadata.name"},
		},
		{
			name:    "name not RFC-1035",
			fixture: replicaSetFixture,
			mutate:  func(in *corev1alpha1.Instance) { in.Name = "1-orders" },
			want:    []string{"metadata.name"},
		},
		{
			name:    "even engine replicas",
			fixture: replicaSetFixture,
			mutate:  component(common.ComponentEngine, func(c *corev1alpha1.ComponentSpec) { c.Replicas = pointer.ToInt32(2) }),
			want:    []string{"spec.components[engine].replicas"},
		},
		{
			name:    "zero engine replicas",
			fixture: replicaSetFixture,
			mutate:  component(common.ComponentEngine, func(c *corev1alpha1.ComponentSpec) { c.Replicas = pointer.ToInt32(0) }),
			want:    []string{"spec.components[engine].replicas"},
		},
		// Replicas and resources left unset get the provider's default and
		// no limits; the storage size is required (spec 015, E2).
		{
			name:    "minimal replica set",
			fixture: replicaSetFixture,
			mutate: func(in *corev1alpha1.Instance) {
				in.Spec.Components = map[string]corev1alpha1.ComponentSpec{common.ComponentEngine: sizedOnly("25Gi")}
			},
		},
		{
			name:    "minimal sharded cluster",
			fixture: shardedFixture,
			mutate: func(in *corev1alpha1.Instance) {
				in.Spec.Topology.Parameters = nil
				in.Spec.Components = map[string]corev1alpha1.ComponentSpec{
					common.ComponentEngine:       sizedOnly("25Gi"),
					common.ComponentConfigServer: sizedOnly("25Gi"),
					common.ComponentProxy:        {},
				}
			},
		},
		{
			name:    "engine without storage",
			fixture: replicaSetFixture,
			mutate:  component(common.ComponentEngine, func(c *corev1alpha1.ComponentSpec) { c.Storage = nil }),
			want:    []string{"spec.components[engine].storage.size"},
		},
		{
			name:    "engine storage without a size",
			fixture: replicaSetFixture,
			mutate: component(common.ComponentEngine, func(c *corev1alpha1.ComponentSpec) {
				c.Storage = &corev1alpha1.Storage{}
			}),
			want: []string{"spec.components[engine].storage.size"},
		},
		{
			// Every release since v0.2.0 required the engine's size, so a
			// stored Instance is no exception.
			name:    "stored engine storage without a size",
			fixture: replicaSetFixture,
			mutate: func(in *corev1alpha1.Instance) {
				in.ResourceVersion = "42"
				component(common.ComponentEngine, func(c *corev1alpha1.ComponentSpec) { c.Storage = nil })(in)
			},
			want: []string{"spec.components[engine].storage.size"},
		},
		{
			name:    "engine without replicas",
			fixture: replicaSetFixture,
			mutate:  component(common.ComponentEngine, func(c *corev1alpha1.ComponentSpec) { c.Replicas = nil }),
		},
		{
			name:    "config server without replicas",
			fixture: shardedFixture,
			mutate:  component(common.ComponentConfigServer, func(c *corev1alpha1.ComponentSpec) { c.Replicas = nil }),
		},
		{
			// Core checks only a storage that is set.
			name:    "config server without storage",
			fixture: shardedFixture,
			mutate:  component(common.ComponentConfigServer, func(c *corev1alpha1.ComponentSpec) { c.Storage = nil }),
			want:    []string{"spec.components[configServer].storage.size"},
		},
		{
			name:    "config server storage without a size",
			fixture: shardedFixture,
			mutate: component(common.ComponentConfigServer, func(c *corev1alpha1.ComponentSpec) {
				c.Storage = &corev1alpha1.Storage{}
			}),
			want: []string{"spec.components[configServer].storage.size"},
		},
		{
			// LEGACY: a stored Instance, as Validate sees it before a Sync,
			// is rejected too. Core keeps applying the generation it was
			// synced at, with a SpecOutdated notice.
			name:    "stored config server storage without a size",
			fixture: shardedFixture,
			mutate: func(in *corev1alpha1.Instance) {
				in.ResourceVersion = "42"
				component(common.ComponentConfigServer, func(c *corev1alpha1.ComponentSpec) {
					c.Storage = &corev1alpha1.Storage{}
				})(in)
			},
			want: []string{"spec.components[configServer].storage.size"},
		},
		{
			name:    "replica set engine at v1 minimums",
			fixture: replicaSetFixture,
			mutate: component(common.ComponentEngine, func(c *corev1alpha1.ComponentSpec) {
				c.Storage.Size = resource.MustParse("1G")
				c.Resources.Limits[corev1.ResourceMemory] = resource.MustParse("512M")
			}),
		},
		{
			name:    "sharded engine at v1 minimums",
			fixture: shardedFixture,
			mutate: component(common.ComponentEngine, func(c *corev1alpha1.ComponentSpec) {
				c.Storage.Size = resource.MustParse("1G")
				c.Resources.Limits[corev1.ResourceMemory] = resource.MustParse("512M")
			}),
		},
		{
			name:    "engine storage one byte below minimum",
			fixture: replicaSetFixture,
			mutate: component(common.ComponentEngine, func(c *corev1alpha1.ComponentSpec) {
				c.Storage.Size = resource.MustParse("999999999")
			}),
			want: []string{"spec.components[engine].storage.size"},
		},
		{
			name:    "engine memory one byte below minimum",
			fixture: replicaSetFixture,
			mutate: component(common.ComponentEngine, func(c *corev1alpha1.ComponentSpec) {
				c.Resources.Limits[corev1.ResourceMemory] = resource.MustParse("511999999")
			}),
			want: []string{"spec.components[engine].resources.limits[memory]"},
		},
		{
			name:    "engine CPU below minimum",
			fixture: replicaSetFixture,
			mutate: component(common.ComponentEngine, func(c *corev1alpha1.ComponentSpec) {
				c.Resources.Limits[corev1.ResourceCPU] = resource.MustParse("599m")
			}),
			want: []string{"spec.components[engine].resources.limits[cpu]"},
		},
		{
			name:    "engine storage too small",
			fixture: replicaSetFixture,
			mutate: component(common.ComponentEngine, func(c *corev1alpha1.ComponentSpec) {
				c.Storage.Size = resource.MustParse("512Mi")
			}),
			want: []string{"spec.components[engine].storage.size"},
		},
		{
			name:    "engine without resources",
			fixture: replicaSetFixture,
			mutate:  component(common.ComponentEngine, func(c *corev1alpha1.ComponentSpec) { c.Resources = nil }),
		},
		{
			// {} asks for no limits.
			name:    "engine without limits",
			fixture: replicaSetFixture,
			mutate: component(common.ComponentEngine, func(c *corev1alpha1.ComponentSpec) {
				c.Resources = &corev1.ResourceRequirements{}
			}),
		},
		{
			name:    "engine limits too small or missing",
			fixture: replicaSetFixture,
			mutate: component(common.ComponentEngine, func(c *corev1alpha1.ComponentSpec) {
				c.Resources.Limits = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")}
			}),
			want: []string{
				"spec.components[engine].resources.limits[memory]",
				"spec.components[engine].resources.limits[cpu]",
			},
		},
		{
			// Requests alone would leave mongod without a memory limit.
			name:    "engine requests without a memory limit",
			fixture: replicaSetFixture,
			mutate: component(common.ComponentEngine, func(c *corev1alpha1.ComponentSpec) {
				c.Resources = &corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
				}
			}),
			want: []string{"spec.components[engine].resources.limits[memory]"},
		},
		{
			name:    "engine with a memory limit only",
			fixture: replicaSetFixture,
			mutate: component(common.ComponentEngine, func(c *corev1alpha1.ComponentSpec) {
				c.Resources = &corev1.ResourceRequirements{
					Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("8Gi")},
				}
			}),
		},
		{
			name:    "config server CPU limit without a memory limit",
			fixture: shardedFixture,
			mutate: component(common.ComponentConfigServer, func(c *corev1alpha1.ComponentSpec) {
				c.Resources = &corev1.ResourceRequirements{
					Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
				}
			}),
			want: []string{"spec.components[configServer].resources.limits[memory]"},
		},
		{
			name:    "config server without limits",
			fixture: shardedFixture,
			mutate: component(common.ComponentConfigServer, func(c *corev1alpha1.ComponentSpec) {
				c.Resources = &corev1.ResourceRequirements{}
			}),
		},
		{
			// mongos holds no data: its memory limit stays optional.
			name:    "mongos CPU limit only",
			fixture: shardedFixture,
			mutate: component(common.ComponentProxy, func(c *corev1alpha1.ComponentSpec) {
				c.Resources = &corev1.ResourceRequirements{
					Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
				}
			}),
		},
		{
			name:    "engine requests above limits",
			fixture: replicaSetFixture,
			mutate: component(common.ComponentEngine, func(c *corev1alpha1.ComponentSpec) {
				c.Resources.Requests = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("8Gi")}
			}),
			want: []string{"spec.components[engine].resources.requests[memory]"},
		},
		{
			name:    "mongos requests above limits",
			fixture: shardedFixture,
			mutate: component(common.ComponentProxy, func(c *corev1alpha1.ComponentSpec) {
				c.Resources = &corev1.ResourceRequirements{
					Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
				}
			}),
			want: []string{"spec.components[proxy].resources.requests[cpu]"},
		},
		{
			// Hidden members take the limits they leave unset from the engine.
			name:    "hidden requests above the engine's limits",
			fixture: replicaSetFixture,
			mutate: func(in *corev1alpha1.Instance) {
				in.Spec.Components[common.ComponentHidden] = corev1alpha1.ComponentSpec{
					Replicas: pointer.ToInt32(2),
					Resources: &corev1.ResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("8Gi")},
					},
				}
			},
			want: []string{"spec.components[hidden].resources.requests[memory]"},
		},
		{
			name:    "unsupported engine service type",
			fixture: replicaSetFixture,
			mutate: component(common.ComponentEngine, func(c *corev1alpha1.ComponentSpec) {
				c.Service = &corev1alpha1.Service{ServiceType: corev1.ServiceTypeExternalName}
			}),
			want: []string{"spec.components[engine].service.serviceType"},
		},
		{
			name:    "engine version outside the catalog",
			fixture: replicaSetFixture,
			mutate:  component(common.ComponentEngine, func(c *corev1alpha1.ComponentSpec) { c.Version = "5.0.0" }),
			want:    []string{"spec.components[engine].version"},
		},
		{
			name:    "unknown engine parameter",
			fixture: replicaSetFixture,
			mutate: component(common.ComponentEngine, func(c *corev1alpha1.ComponentSpec) {
				c.Parameters = &runtime.RawExtension{Raw: []byte(`{"configration":"net:\n  maxIncomingConnections: 100"}`)}
			}),
			want: []string{"spec.components[engine].parameters.configration"},
		},
		{
			name:    "engine service in a sharded cluster",
			fixture: shardedFixture,
			mutate: component(common.ComponentEngine, func(c *corev1alpha1.ComponentSpec) {
				c.Service = &corev1alpha1.Service{ServiceType: corev1.ServiceTypeLoadBalancer}
			}),
			want: []string{"spec.components[engine].service"},
		},
		{
			name:    "unsupported proxy service type",
			fixture: shardedFixture,
			mutate: component(common.ComponentProxy, func(c *corev1alpha1.ComponentSpec) {
				c.Service = &corev1alpha1.Service{ServiceType: corev1.ServiceTypeExternalName}
			}),
			want: []string{"spec.components[proxy].service.serviceType"},
		},
		{
			name:    "sharded cluster without a proxy",
			fixture: shardedFixture,
			mutate:  func(in *corev1alpha1.Instance) { delete(in.Spec.Components, common.ComponentProxy) },
			want:    []string{"spec.components[proxy]"},
		},
		{
			name:    "no shards",
			fixture: shardedFixture,
			mutate: func(in *corev1alpha1.Instance) {
				in.Spec.Topology.Parameters = &runtime.RawExtension{Raw: []byte(`{"numShards":0}`)}
			},
			want: []string{"spec.topology.parameters.numShards"},
		},
		{
			name:    "even config servers",
			fixture: shardedFixture,
			mutate: component(common.ComponentConfigServer, func(c *corev1alpha1.ComponentSpec) {
				c.Replicas = pointer.ToInt32(2)
			}),
			want: []string{"spec.components[configServer].replicas"},
		},
		{
			name:    "one config server for a multi-node engine",
			fixture: shardedFixture,
			mutate: component(common.ComponentConfigServer, func(c *corev1alpha1.ComponentSpec) {
				c.Replicas = pointer.ToInt32(1)
			}),
			want: []string{"spec.components[configServer].replicas"},
		},
		{
			name:    "one config server for a single-node engine",
			fixture: shardedFixture,
			mutate: func(in *corev1alpha1.Instance) {
				component(common.ComponentEngine, func(c *corev1alpha1.ComponentSpec) { c.Replicas = pointer.ToInt32(1) })(in)
				component(common.ComponentConfigServer, func(c *corev1alpha1.ComponentSpec) { c.Replicas = pointer.ToInt32(1) })(in)
			},
		},
		{
			name:    "backup data source without a backup",
			fixture: replicaSetFixture,
			mutate: func(in *corev1alpha1.Instance) {
				in.Spec.DataSource = &backupv1alpha1.DataSource{Type: backupv1alpha1.DataSourceTypeBackup}
			},
			want: []string{"spec.dataSource.backup"},
		},
		{
			name:    "user secret when seeding from an Instance",
			fixture: replicaSetFixture,
			mutate: func(in *corev1alpha1.Instance) {
				in.Spec.DataSource = &backupv1alpha1.DataSource{Type: backupv1alpha1.DataSourceTypePointInTime}
				in.Spec.UserSecretRef = &commonv1alpha1.SecretRef{Name: "orders-users"}
			},
			want: []string{"spec.userSecretRef"},
		},
		{
			name:    "no topology and no engine",
			fixture: replicaSetFixture,
			mutate: func(in *corev1alpha1.Instance) {
				in.Spec.Topology = nil
				delete(in.Spec.Components, common.ComponentEngine)
			},
			want: []string{"spec.components[engine]"},
		},
		{
			name:    "two hidden members",
			fixture: replicaSetFixture,
			mutate: func(in *corev1alpha1.Instance) {
				in.Spec.Components[common.ComponentHidden] = corev1alpha1.ComponentSpec{Replicas: pointer.ToInt32(2)}
			},
		},
		{
			name:    "odd number of hidden members",
			fixture: replicaSetFixture,
			mutate: func(in *corev1alpha1.Instance) {
				in.Spec.Components[common.ComponentHidden] = corev1alpha1.ComponentSpec{Replicas: pointer.ToInt32(1)}
			},
			want: []string{"spec.components[hidden].replicas", "spec.components[hidden].replicas"},
		},
		{
			name:    "more than seven voting members",
			fixture: replicaSetFixture,
			mutate: func(in *corev1alpha1.Instance) {
				in.Spec.Components[common.ComponentHidden] = corev1alpha1.ComponentSpec{Replicas: pointer.ToInt32(6)}
			},
			want: []string{"spec.components[hidden].replicas"},
		},
		{
			name:    "hidden members in a sharded cluster",
			fixture: shardedFixture,
			mutate: func(in *corev1alpha1.Instance) {
				in.Spec.Components[common.ComponentHidden] = corev1alpha1.ComponentSpec{Replicas: pointer.ToInt32(2)}
			},
			want: []string{"spec.components[hidden]"},
		},
		{
			name:    "hidden members at v1 minimums",
			fixture: replicaSetFixture,
			mutate: func(in *corev1alpha1.Instance) {
				in.Spec.Components[common.ComponentHidden] = corev1alpha1.ComponentSpec{
					Replicas: pointer.ToInt32(2),
					Storage:  &corev1alpha1.Storage{Size: resource.MustParse("1G")},
					Resources: &corev1.ResourceRequirements{Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("600m"),
						corev1.ResourceMemory: resource.MustParse("512M"),
					}},
				}
			},
		},
		{
			name:    "hidden members one byte below minimums",
			fixture: replicaSetFixture,
			mutate: func(in *corev1alpha1.Instance) {
				in.Spec.Components[common.ComponentHidden] = corev1alpha1.ComponentSpec{
					Replicas: pointer.ToInt32(2),
					Storage:  &corev1alpha1.Storage{Size: resource.MustParse("999999999")},
					Resources: &corev1.ResourceRequirements{Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("600m"),
						corev1.ResourceMemory: resource.MustParse("511999999"),
					}},
				}
			},
			want: []string{
				"spec.components[hidden].storage.size",
				"spec.components[hidden].resources.limits[memory]",
			},
		},
		{
			name:    "hidden members below the minimums",
			fixture: replicaSetFixture,
			mutate: func(in *corev1alpha1.Instance) {
				in.Spec.Components[common.ComponentHidden] = corev1alpha1.ComponentSpec{
					Replicas: pointer.ToInt32(2),
					Storage:  &corev1alpha1.Storage{Size: resource.MustParse("100Mi")},
					Resources: &corev1.ResourceRequirements{Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("100m"),
						corev1.ResourceMemory: resource.MustParse("128Mi"),
					}},
				}
			},
			want: []string{
				"spec.components[hidden].storage.size",
				"spec.components[hidden].resources.limits[cpu]",
				"spec.components[hidden].resources.limits[memory]",
			},
		},
		{
			name:    "TLS required with an issuer",
			fixture: replicaSetFixture,
			mutate:  parameters(`{"tls":{"mode":"requireTLS","issuer":{"name":"corp-ca","kind":"ClusterIssuer"}}}`),
		},
		{
			name:    "unknown TLS mode",
			fixture: replicaSetFixture,
			mutate:  parameters(`{"tls":{"mode":"allowTLS"}}`),
			want:    []string{"spec.parameters.tls.mode"},
		},
		{
			name:    "unknown issuer kind",
			fixture: replicaSetFixture,
			mutate:  parameters(`{"tls":{"issuer":{"name":"ca","kind":"Vault"}}}`),
			want:    []string{"spec.parameters.tls.issuer.kind"},
		},
		{
			name:    "external issuer",
			fixture: replicaSetFixture,
			mutate:  parameters(`{"tls":{"issuer":{"name":"pca","kind":"AWSPCAClusterIssuer","group":"awspca.cert-manager.io"}}}`),
		},
		{
			name:    "external issuer group with a cert-manager kind",
			fixture: replicaSetFixture,
			mutate:  parameters(`{"tls":{"issuer":{"name":"pca","kind":"ClusterIssuer","group":"awspca.cert-manager.io"}}}`),
			want:    []string{"spec.parameters.tls.issuer.kind"},
		},
		{
			name:    "invalid issuer group",
			fixture: replicaSetFixture,
			mutate:  parameters(`{"tls":{"issuer":{"name":"pca","kind":"AWSPCAIssuer","group":"AWS PCA"}}}`),
			want:    []string{"spec.parameters.tls.issuer.group"},
		},
		{
			name:    "additional names",
			fixture: replicaSetFixture,
			mutate:  parameters(`{"tls":{"issuer":{"name":"corp-ca"},"additionalNames":["mongo.example.com"]}}`),
			want:    []string{"spec.parameters.tls.additionalNames"},
		},
		{
			name:    "certificates without TLS",
			fixture: replicaSetFixture,
			mutate:  parameters(`{"tls":{"mode":"disabled","certificateSecretName":"mine"}}`),
			want:    []string{"spec.parameters.tls"},
		},
		{
			name:    "internal certificate alone",
			fixture: replicaSetFixture,
			mutate:  parameters(`{"tls":{"internalCertificateSecretName":"mine"}}`),
			want:    []string{"spec.parameters.tls.certificateSecretName"},
		},
		{
			name:    "certificates and issuer",
			fixture: replicaSetFixture,
			mutate:  parameters(`{"tls":{"certificateSecretName":"mine","issuer":{"name":"ca"}}}`),
			want:    []string{"spec.parameters.tls.issuer"},
		},
		{
			name:    "unknown TLS parameter",
			fixture: replicaSetFixture,
			mutate:  parameters(`{"tls":{"mod":"requireTLS"}}`),
			want:    []string{"spec.parameters.tls.mod"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			in := validationtest.Load(t, tt.fixture)
			if tt.mutate != nil {
				tt.mutate(in)
			}

			res := v.Run(in, nil)

			var got []string
			for _, err := range res.Errors {
				got = append(got, err.Field)
			}
			assert.Equal(t, tt.want, got, "errors: %v", res.Errors)
		})
	}
}

// TestValidateTLSTransition runs the pipeline as admission does on an update,
// with the stored Instance as the previous one.
func TestValidateTLSTransition(t *testing.T) {
	t.Parallel()
	v := validationtest.New(t, NewPSMDBProviderInterface(), providerSpecPath)
	// stored returns the Instance as stored before the update. The runtime
	// records the version it applies once the provider has reconciled the
	// Instance, which is when its cluster may exist.
	stored := func(reconciled bool, raw string) *corev1alpha1.Instance {
		in := validationtest.Load(t, replicaSetFixture)
		if raw != "" {
			parameters(raw)(in)
		}
		if reconciled {
			in.Status.Version = "8.0"
		}
		return in
	}

	tests := []struct {
		name string
		old  *corev1alpha1.Instance
		raw  string
		want []string
	}{
		{
			name: "TLS turned off",
			old:  stored(true, ""),
			raw:  `{"tls":{"mode":"disabled"}}`,
			want: []string{"spec.parameters.tls.mode"},
		},
		{
			name: "TLS turned on",
			old:  stored(true, `{"tls":{"mode":"disabled"}}`),
			want: []string{"spec.parameters.tls.mode"},
		},
		{
			name: "TLS required instead of preferred",
			old:  stored(true, ""),
			raw:  `{"tls":{"mode":"requireTLS"}}`,
		},
		{
			name: "issuer added",
			old:  stored(true, ""),
			raw:  `{"tls":{"issuer":{"name":"corp-ca"}}}`,
			want: []string{"spec.parameters.tls"},
		},
		{
			name: "default issuer group spelled out",
			old:  stored(true, `{"tls":{"issuer":{"name":"corp-ca"}}}`),
			raw:  `{"tls":{"issuer":{"name":"corp-ca","kind":"Issuer","group":"cert-manager.io"}}}`,
		},
		{
			name: "issuer group changed",
			old:  stored(true, `{"tls":{"issuer":{"name":"pca","kind":"AWSPCAIssuer","group":"awspca.cert-manager.io"}}}`),
			raw:  `{"tls":{"issuer":{"name":"pca","kind":"AWSPCAIssuer","group":"other.example.com"}}}`,
			want: []string{"spec.parameters.tls"},
		},
		{
			name: "TLS turned off before the cluster is created",
			old:  stored(false, ""),
			raw:  `{"tls":{"mode":"disabled"}}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			in := validationtest.Load(t, replicaSetFixture)
			if tt.raw != "" {
				parameters(tt.raw)(in)
			}

			res := v.Run(in, tt.old)

			var got []string
			for _, err := range res.Errors {
				got = append(got, err.Field)
			}
			assert.Equal(t, tt.want, got, "errors: %v", res.Errors)
		})
	}
}

// TestValidateLegacyStorageSize runs the pipeline as admission and Sync do on
// a sharded Instance whose config servers may set no storage size,
// which releases before v2.0.0 accepted. The pipeline rejects it in every
// case; core's ratchets keep a legacy one running and editable, and apply
// an edit only once the size is set.
func TestValidateLegacyStorageSize(t *testing.T) {
	t.Parallel()
	v := validationtest.New(t, NewPSMDBProviderInterface(), providerSpecPath)
	// withSize is the fixture whose config servers set size, or no size
	// when it is empty. The stored one has been reconciled.
	withSize := func(size string, stored bool) *corev1alpha1.Instance {
		in := validationtest.Load(t, shardedFixture)
		component(common.ComponentConfigServer, func(c *corev1alpha1.ComponentSpec) {
			c.Storage = &corev1alpha1.Storage{}
			if size != "" {
				c.Storage.Size = resource.MustParse(size)
			}
		})(in)
		if stored {
			in.ResourceVersion = "42"
		}
		return in
	}

	tests := []struct {
		name string
		old  *corev1alpha1.Instance
		in   *corev1alpha1.Instance
		want []string
	}{
		{
			// As before each Sync: core keeps applying the generation it
			// synced, with a SpecOutdated notice naming the error.
			name: "legacy Instance synced",
			in:   withSize("", true),
			want: []string{"spec.components[configServer].storage.size"},
		},
		{
			name: "new Instance",
			in:   withSize("", false),
			want: []string{"spec.components[configServer].storage.size"},
		},
		{
			// Core's admission drops the error the stored Instance had too,
			// so the edit is admitted, and its reconciler applies a new
			// generation only once it passes.
			name: "legacy Instance edited",
			old:  withSize("", true),
			in:   withSize("", true),
			want: []string{"spec.components[configServer].storage.size"},
		},
		{
			name: "legacy Instance given its size",
			old:  withSize("", true),
			in:   withSize("10Gi", true),
		},
		{
			name: "size removed",
			old:  withSize("25Gi", true),
			in:   withSize("", true),
			want: []string{"spec.components[configServer].storage.size"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			res := v.Run(tt.in, tt.old)

			var got []string
			for _, err := range res.Errors {
				got = append(got, err.Field)
			}
			assert.Equal(t, tt.want, got, "errors: %v", res.Errors)
		})
	}
}
