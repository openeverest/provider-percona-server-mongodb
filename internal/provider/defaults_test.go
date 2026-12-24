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
	"context"
	"testing"

	"github.com/AlekSi/pointer"
	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	commonv1alpha1 "github.com/openeverest/openeverest/v2/api/common/v1alpha1"
	corev1alpha1 "github.com/openeverest/openeverest/v2/api/core/v1alpha1"
	"github.com/openeverest/openeverest/v2/provider-runtime/controller"

	"github.com/openeverest/provider-percona-server-mongodb/internal/common"
)

// The GA values of spec 015, section 4.13. They are frozen from v2.0.0 GA
// until the provider declares them as defaults: a test failing here means a
// running cluster would be resized.
const (
	gaReplicas            = 3
	gaNumShards           = 2
	gaStorage             = "25Gi"
	gaEngineCPU           = "1"
	gaEngineMemory        = "4Gi"
	gaConfigServerCPU     = "1"
	gaConfigServerMemory  = "2Gi"
	gaMongosCPU           = "1"
	gaMongosMemory        = "2Gi"
	defaultsTestName      = "minimal"
	defaultsTestNamespace = "db"
)

// minimalInstance is the smallest Instance a topology allows: its required
// components, each with nothing set.
func minimalInstance(topology string) *corev1alpha1.Instance {
	components := map[string]corev1alpha1.ComponentSpec{
		common.ComponentEngine: {},
	}
	if topology == "sharded" {
		components[common.ComponentConfigServer] = corev1alpha1.ComponentSpec{}
		components[common.ComponentProxy] = corev1alpha1.ComponentSpec{}
	}
	return &corev1alpha1.Instance{
		ObjectMeta: metav1.ObjectMeta{Name: defaultsTestName, Namespace: defaultsTestNamespace},
		Spec: corev1alpha1.InstanceSpec{
			ProviderRef: commonv1alpha1.ObjectRef{Name: "percona-server-mongodb"},
			Topology:    &corev1alpha1.TopologySpec{Type: topology},
			Components:  components,
		},
	}
}

// synced runs Sync on the Instance and returns the PerconaServerMongoDB it
// applied.
func synced(t *testing.T, in *corev1alpha1.Instance) *psmdbv1.PerconaServerMongoDB {
	t.Helper()

	p := NewPSMDBProviderInterface()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, p.Types()(scheme))

	provider := &corev1alpha1.Provider{
		ObjectMeta: metav1.ObjectMeta{Name: p.Name()},
		Spec:       loadProviderSpec(t),
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(in, provider).Build()
	c := controller.NewContext(context.Background(), cl, in, p.Name())

	require.NoError(t, p.Sync(c))

	psmdb := &psmdbv1.PerconaServerMongoDB{}
	require.NoError(t, c.Get(psmdb, in.Name))
	return psmdb
}

func assertQuantity(t *testing.T, want string, got resource.Quantity, msgAndArgs ...any) {
	t.Helper()
	assert.Truef(t, got.Equal(resource.MustParse(want)), "want %s, got %s: %v", want, got.String(), msgAndArgs)
}

func assertLimits(t *testing.T, cpu, memory string, got corev1.ResourceRequirements, what string) {
	t.Helper()
	assertQuantity(t, cpu, got.Limits[corev1.ResourceCPU], what+" CPU")
	assertQuantity(t, memory, got.Limits[corev1.ResourceMemory], what+" memory")
	assert.Empty(t, got.Requests, what+" requests")
}

func assertStorage(t *testing.T, size string, volume *psmdbv1.VolumeSpec, what string) {
	t.Helper()
	assertQuantity(t, size, storageRequest(t, volume), what+" storage")
}

// TestMinimalInstanceGetsTheGAValues checks what a minimal Instance of each
// topology runs: the values the uiSchema and the defaults: blocks in
// topology.yaml carry too.
func TestMinimalInstanceGetsTheGAValues(t *testing.T) {
	t.Parallel()

	t.Run("replicaSet", func(t *testing.T) {
		t.Parallel()
		psmdb := synced(t, minimalInstance("replicaSet"))

		assert.False(t, psmdb.Spec.Sharding.Enabled)
		require.Len(t, psmdb.Spec.Replsets, 1)
		rs := psmdb.Spec.Replsets[0]
		assert.Equal(t, int32(gaReplicas), rs.Size)
		assertLimits(t, gaEngineCPU, gaEngineMemory, rs.Resources, "engine")
		assertStorage(t, gaStorage, rs.VolumeSpec, "engine")
		assert.Nil(t, rs.VolumeSpec.PersistentVolumeClaim.StorageClassName)
		assert.False(t, rs.Hidden.Enabled)
		assert.True(t, rs.Expose.Enabled)
		assert.Equal(t, corev1.ServiceTypeClusterIP, rs.Expose.ExposeType)
	})

	t.Run("replicaSet with hidden members", func(t *testing.T) {
		t.Parallel()
		in := minimalInstance("replicaSet")
		in.Spec.Components[common.ComponentHidden] = corev1alpha1.ComponentSpec{Replicas: pointer.ToInt32(2)}
		psmdb := synced(t, in)

		hidden := psmdb.Spec.Replsets[0].Hidden
		require.True(t, hidden.Enabled)
		assertLimits(t, gaEngineCPU, gaEngineMemory, hidden.Resources, "hidden")
		assertStorage(t, gaStorage, hidden.VolumeSpec, "hidden")
	})

	t.Run("sharded", func(t *testing.T) {
		t.Parallel()
		psmdb := synced(t, minimalInstance("sharded"))

		require.True(t, psmdb.Spec.Sharding.Enabled)
		require.Len(t, psmdb.Spec.Replsets, gaNumShards)
		for _, rs := range psmdb.Spec.Replsets {
			assert.Equal(t, int32(gaReplicas), rs.Size, rs.Name)
			assertLimits(t, gaEngineCPU, gaEngineMemory, rs.Resources, rs.Name)
			assertStorage(t, gaStorage, rs.VolumeSpec, rs.Name)
			assert.False(t, rs.Expose.Enabled, rs.Name)
		}

		cfg := psmdb.Spec.Sharding.ConfigsvrReplSet
		require.NotNil(t, cfg)
		assert.Equal(t, int32(gaReplicas), cfg.Size)
		assertLimits(t, gaConfigServerCPU, gaConfigServerMemory, cfg.Resources, "configServer")
		assertStorage(t, gaStorage, cfg.VolumeSpec, "configServer")

		mongos := psmdb.Spec.Sharding.Mongos
		require.NotNil(t, mongos)
		assert.Equal(t, int32(gaReplicas), mongos.Size)
		assertLimits(t, gaMongosCPU, gaMongosMemory, mongos.Resources, "mongos")
		assert.Equal(t, corev1.ServiceTypeClusterIP, mongos.Expose.ExposeType)
	})
}

// TestEmptyResourcesAskForNoLimits checks the defaultable resources: {} is
// a value, no limits, that the fallback never overrides.
func TestEmptyResourcesAskForNoLimits(t *testing.T) {
	t.Parallel()

	in := minimalInstance("sharded")
	for _, name := range []string{common.ComponentEngine, common.ComponentConfigServer, common.ComponentProxy} {
		component := in.Spec.Components[name]
		component.Resources = &corev1.ResourceRequirements{}
		in.Spec.Components[name] = component
	}
	psmdb := synced(t, in)

	for _, rs := range psmdb.Spec.Replsets {
		assert.Empty(t, rs.Resources.Limits, rs.Name)
	}
	assert.Empty(t, psmdb.Spec.Sharding.ConfigsvrReplSet.Resources.Limits, "configServer")
	assert.Empty(t, psmdb.Spec.Sharding.Mongos.Resources.Limits, "mongos")
}

// TestEmptyStorageGetsTheDefaultSize checks the defaultable storage, which
// is defaulted leaf by leaf: {} gets the default size.
func TestEmptyStorageGetsTheDefaultSize(t *testing.T) {
	t.Parallel()

	bare := synced(t, minimalInstance("sharded"))
	in := minimalInstance("sharded")
	for _, name := range []string{common.ComponentEngine, common.ComponentConfigServer} {
		component := in.Spec.Components[name]
		component.Storage = &corev1alpha1.Storage{}
		in.Spec.Components[name] = component
	}

	assert.Equal(t, bare.Spec, synced(t, in).Spec)
}

// TestEmptyFollowsAbsence checks every group classified as following
// absence in topology.yaml: Sync gives {} exactly what it gives absence.
func TestEmptyFollowsAbsence(t *testing.T) {
	t.Parallel()

	withHidden := func(in *corev1alpha1.Instance) *corev1alpha1.Instance {
		in.Spec.Components[common.ComponentHidden] = corev1alpha1.ComponentSpec{Replicas: pointer.ToInt32(2)}
		return in
	}
	withBackupAgent := func(in *corev1alpha1.Instance) *corev1alpha1.Instance {
		in.Spec.Components[common.ComponentBackupAgent] = corev1alpha1.ComponentSpec{}
		return in
	}
	sizedEngine := func(in *corev1alpha1.Instance) *corev1alpha1.Instance {
		in.Spec.Components[common.ComponentEngine] = hiddenTestEngine()
		return in
	}
	resources := func(c *corev1alpha1.ComponentSpec) { c.Resources = &corev1.ResourceRequirements{} }
	storage := func(c *corev1alpha1.ComponentSpec) { c.Storage = &corev1alpha1.Storage{} }
	scheduling := func(c *corev1alpha1.ComponentSpec) { c.SchedulingPolicy = &commonv1alpha1.SchedulingPolicy{} }

	tests := []struct {
		name      string
		instance  func() *corev1alpha1.Instance
		component string
		empty     func(*corev1alpha1.ComponentSpec)
	}{
		{"hidden resources", func() *corev1alpha1.Instance { return withHidden(minimalInstance("replicaSet")) }, common.ComponentHidden, resources},
		{"hidden storage", func() *corev1alpha1.Instance { return withHidden(minimalInstance("replicaSet")) }, common.ComponentHidden, storage},
		{"hidden resources, sized engine", func() *corev1alpha1.Instance {
			return withHidden(sizedEngine(minimalInstance("replicaSet")))
		}, common.ComponentHidden, resources},
		{"hidden storage, sized engine", func() *corev1alpha1.Instance {
			return withHidden(sizedEngine(minimalInstance("replicaSet")))
		}, common.ComponentHidden, storage},
		{"hidden schedulingPolicy", func() *corev1alpha1.Instance { return withHidden(minimalInstance("replicaSet")) }, common.ComponentHidden, scheduling},
		{"engine schedulingPolicy", func() *corev1alpha1.Instance { return minimalInstance("replicaSet") }, common.ComponentEngine, scheduling},
		{"sharded engine schedulingPolicy", func() *corev1alpha1.Instance { return minimalInstance("sharded") }, common.ComponentEngine, scheduling},
		{"configServer schedulingPolicy", func() *corev1alpha1.Instance { return minimalInstance("sharded") }, common.ComponentConfigServer, scheduling},
		{"proxy schedulingPolicy", func() *corev1alpha1.Instance { return minimalInstance("sharded") }, common.ComponentProxy, scheduling},
		{"backupAgent resources", func() *corev1alpha1.Instance { return withBackupAgent(minimalInstance("replicaSet")) }, common.ComponentBackupAgent, resources},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			absent := synced(t, tt.instance())

			in := tt.instance()
			component := in.Spec.Components[tt.component]
			tt.empty(&component)
			in.Spec.Components[tt.component] = component

			assert.Equal(t, absent.Spec, synced(t, in).Spec)
		})
	}
}
