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
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AlekSi/pointer"
	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"

	commonv1alpha1 "github.com/openeverest/openeverest/v2/api/common/v1alpha1"
	corev1alpha1 "github.com/openeverest/openeverest/v2/api/core/v1alpha1"
	"github.com/openeverest/openeverest/v2/provider-runtime/controller"

	"github.com/openeverest/provider-percona-server-mongodb/internal/common"
)

// The shape defaults and documented constants of spec 015, E2. They are
// frozen from the provider's first release built for v2.0.0: a test failing
// here means a running cluster would change. Capacity has no default.
const (
	gaReplicas            = 3
	gaNumShards           = 2
	gaBackupAgentCPU      = "300m"
	gaBackupAgentMemory   = "1G"
	legacySize            = "10Gi"
	testStorage           = "30Gi"
	defaultsTestName      = "minimal"
	defaultsTestNamespace = "db"
)

var topologies = []string{"replicaSet", "sharded"}

// minimalInstance is the smallest Instance a topology allows: its required
// components, each with nothing set but the storage size it requires.
func minimalInstance(topology string) *corev1alpha1.Instance {
	components := map[string]corev1alpha1.ComponentSpec{
		common.ComponentEngine: sizedOnly(testStorage),
	}
	if topology == "sharded" {
		components[common.ComponentConfigServer] = sizedOnly(testStorage)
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

// syncContext is a Context on a fake cluster holding the Instance, the
// shipped Provider and objs.
func syncContext(t *testing.T, in *corev1alpha1.Instance, objs ...client.Object) (*PSMDBProvider, *controller.Context) {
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
	objs = append(objs, in, provider)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	return p, controller.NewContext(context.Background(), cl, in, p.Name())
}

// synced runs Sync on the Instance and returns the PerconaServerMongoDB it
// applied.
func synced(t *testing.T, in *corev1alpha1.Instance, objs ...client.Object) *psmdbv1.PerconaServerMongoDB {
	t.Helper()

	p, c := syncContext(t, in, objs...)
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

// assertNoLimits checks resources that ask for no requests and no limits.
func assertNoLimits(t *testing.T, got corev1.ResourceRequirements, what string) {
	t.Helper()
	assert.Empty(t, got.Limits, what+" limits")
	assert.Empty(t, got.Requests, what+" requests")
}

func assertStorage(t *testing.T, size string, volume *psmdbv1.VolumeSpec, what string) {
	t.Helper()
	assertQuantity(t, size, storageRequest(t, volume), what+" storage")
}

// assertPrefersOnePodPerNode checks the default scheduling policy: one pod
// per node preferred, among the component's own pods.
func assertPrefersOnePodPerNode(t *testing.T, az psmdbv1.MultiAZ, component string) {
	t.Helper()
	require.NotNil(t, az.Affinity, component)
	assert.Nil(t, az.Affinity.TopologyKey, component)
	require.NotNil(t, az.Affinity.Advanced, component)
	require.NotNil(t, az.Affinity.Advanced.PodAntiAffinity, component)
	anti := az.Affinity.Advanced.PodAntiAffinity
	assert.Empty(t, anti.RequiredDuringSchedulingIgnoredDuringExecution, component)
	require.Len(t, anti.PreferredDuringSchedulingIgnoredDuringExecution, 1, component)
	term := anti.PreferredDuringSchedulingIgnoredDuringExecution[0]
	assert.Equal(t, int32(1), term.Weight, component)
	assert.Equal(t, corev1.LabelHostname, term.PodAffinityTerm.TopologyKey, component)
	require.NotNil(t, term.PodAffinityTerm.LabelSelector, component)
	assert.Equal(t, defaultsTestName, term.PodAffinityTerm.LabelSelector.MatchLabels["app.kubernetes.io/instance"], component)
	assert.NotEmpty(t, term.PodAffinityTerm.LabelSelector.MatchLabels["app.kubernetes.io/component"], component)
}

// TestMinimalInstanceGetsTheGAValues checks what a minimal Instance of each
// topology runs: the shape defaults, the size it sets, and no limits.
func TestMinimalInstanceGetsTheGAValues(t *testing.T) {
	t.Parallel()

	t.Run("replicaSet", func(t *testing.T) {
		t.Parallel()
		in := minimalInstance("replicaSet")
		in.Spec.Components[common.ComponentBackupAgent] = corev1alpha1.ComponentSpec{}
		psmdb := synced(t, in)

		assert.False(t, psmdb.Spec.Sharding.Enabled)
		require.Len(t, psmdb.Spec.Replsets, 1)
		rs := psmdb.Spec.Replsets[0]
		assert.Equal(t, int32(gaReplicas), rs.Size)
		assertNoLimits(t, rs.Resources, "engine")
		assertStorage(t, testStorage, rs.VolumeSpec, "engine")
		assert.Nil(t, rs.VolumeSpec.PersistentVolumeClaim.StorageClassName)
		assertPrefersOnePodPerNode(t, rs.MultiAZ, "engine")
		assert.False(t, rs.Hidden.Enabled)
		assert.True(t, rs.Expose.Enabled)
		assert.Equal(t, corev1.ServiceTypeClusterIP, rs.Expose.ExposeType)
		assertLimits(t, gaBackupAgentCPU, gaBackupAgentMemory, psmdb.Spec.Backup.Resources, "backupAgent")
	})

	t.Run("replicaSet with hidden members", func(t *testing.T) {
		t.Parallel()
		in := minimalInstance("replicaSet")
		in.Spec.Components[common.ComponentHidden] = corev1alpha1.ComponentSpec{Replicas: pointer.ToInt32(2)}
		psmdb := synced(t, in)

		hidden := psmdb.Spec.Replsets[0].Hidden
		require.True(t, hidden.Enabled)
		assertNoLimits(t, hidden.Resources, "hidden")
		assertStorage(t, testStorage, hidden.VolumeSpec, "hidden")
		assertPrefersOnePodPerNode(t, hidden.MultiAZ, "hidden")
	})

	t.Run("sharded", func(t *testing.T) {
		t.Parallel()
		psmdb := synced(t, minimalInstance("sharded"))

		require.True(t, psmdb.Spec.Sharding.Enabled)
		require.Len(t, psmdb.Spec.Replsets, gaNumShards)
		for _, rs := range psmdb.Spec.Replsets {
			assert.Equal(t, int32(gaReplicas), rs.Size, rs.Name)
			assertNoLimits(t, rs.Resources, rs.Name)
			assertStorage(t, testStorage, rs.VolumeSpec, rs.Name)
			assertPrefersOnePodPerNode(t, rs.MultiAZ, rs.Name)
			assert.False(t, rs.Expose.Enabled, rs.Name)
		}

		cfg := psmdb.Spec.Sharding.ConfigsvrReplSet
		require.NotNil(t, cfg)
		assert.Equal(t, int32(gaReplicas), cfg.Size)
		assertNoLimits(t, cfg.Resources, "configServer")
		assertStorage(t, testStorage, cfg.VolumeSpec, "configServer")
		assertPrefersOnePodPerNode(t, cfg.MultiAZ, "configServer")

		mongos := psmdb.Spec.Sharding.Mongos
		require.NotNil(t, mongos)
		assert.Equal(t, int32(gaReplicas), mongos.Size)
		assertNoLimits(t, mongos.Resources, "mongos")
		assertPrefersOnePodPerNode(t, mongos.MultiAZ, "mongos")
		assert.Equal(t, corev1.ServiceTypeClusterIP, mongos.Expose.ExposeType)
	})
}

// shardedWith is a minimal sharded Instance with a backup agent, and set
// applied to each of the named components.
func shardedWith(set func(*corev1alpha1.ComponentSpec), names ...string) *corev1alpha1.Instance {
	in := minimalInstance("sharded")
	in.Spec.Components[common.ComponentBackupAgent] = corev1alpha1.ComponentSpec{}
	for _, name := range names {
		component := in.Spec.Components[name]
		set(&component)
		in.Spec.Components[name] = component
	}
	return in
}

// TestEmptyResourcesAskForNoLimits checks the resources: {} asks for no
// limits, which for the engine, the config servers and mongos is also what
// absent means. The backup agent's are defaultable: {} is a value the
// default never overrides.
func TestEmptyResourcesAskForNoLimits(t *testing.T) {
	t.Parallel()

	empty := func(c *corev1alpha1.ComponentSpec) { c.Resources = &corev1.ResourceRequirements{} }
	noLimits := []string{common.ComponentEngine, common.ComponentConfigServer, common.ComponentProxy}

	absent := synced(t, shardedWith(func(*corev1alpha1.ComponentSpec) {}))
	psmdb := synced(t, shardedWith(empty, append(noLimits, common.ComponentBackupAgent)...))

	for _, rs := range psmdb.Spec.Replsets {
		assertNoLimits(t, rs.Resources, rs.Name)
	}
	assertNoLimits(t, psmdb.Spec.Sharding.ConfigsvrReplSet.Resources, "configServer")
	assertNoLimits(t, psmdb.Spec.Sharding.Mongos.Resources, "mongos")
	assertNoLimits(t, psmdb.Spec.Backup.Resources, "backupAgent")

	// Absent and {} are the same everywhere but the backup agent.
	psmdb.Spec.Backup.Resources = absent.Spec.Backup.Resources
	assert.Equal(t, absent.Spec, psmdb.Spec)
}

// TestEmptySchedulingPolicyPlacesPodsAnywhere checks the defaultable
// scheduling policy: {} is a value, no placement rule, that the default
// never overrides, and that turns the operator's own anti-affinity off.
func TestEmptySchedulingPolicyPlacesPodsAnywhere(t *testing.T) {
	t.Parallel()

	psmdb := synced(t, shardedWith(func(c *corev1alpha1.ComponentSpec) {
		c.SchedulingPolicy = &commonv1alpha1.SchedulingPolicy{}
	}, common.ComponentEngine, common.ComponentConfigServer, common.ComponentProxy))

	anywhere := func(az psmdbv1.MultiAZ, component string) {
		require.NotNil(t, az.Affinity, component)
		assert.Equal(t, pointer.ToString(psmdbv1.AffinityOff), az.Affinity.TopologyKey, component)
		assert.Nil(t, az.Affinity.Advanced, component)
		assert.Empty(t, az.TopologySpreadConstraints, component)
	}
	for _, rs := range psmdb.Spec.Replsets {
		anywhere(rs.MultiAZ, rs.Name)
	}
	anywhere(psmdb.Spec.Sharding.ConfigsvrReplSet.MultiAZ, "configServer")
	anywhere(psmdb.Spec.Sharding.Mongos.MultiAZ, "mongos")
}

// TestPodAffinityTermsSelectTheComponentsPods checks that a term selecting
// no pods, as in the presets, selects the component's own, and that a term
// with a selector keeps it.
func TestPodAffinityTermsSelectTheComponentsPods(t *testing.T) {
	t.Parallel()

	own := &metav1.LabelSelector{MatchLabels: map[string]string{"app": "mine"}}
	in := minimalInstance("replicaSet")
	in.Spec.Components[common.ComponentEngine] = corev1alpha1.ComponentSpec{
		SchedulingPolicy: &commonv1alpha1.SchedulingPolicy{
			Affinity: &corev1.Affinity{
				PodAntiAffinity: &corev1.PodAntiAffinity{
					RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{
						{TopologyKey: "topology.kubernetes.io/zone"},
						{TopologyKey: corev1.LabelHostname, LabelSelector: own},
					},
				},
			},
		},
	}
	psmdb := synced(t, in)

	terms := psmdb.Spec.Replsets[0].Affinity.Advanced.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	require.Len(t, terms, 2)
	require.NotNil(t, terms[0].LabelSelector)
	assert.Equal(t, "rs0", terms[0].LabelSelector.MatchLabels["app.kubernetes.io/replset"])
	assert.Equal(t, own, terms[1].LabelSelector)
	// The Instance itself is left alone.
	assert.Nil(t, in.Spec.Components[common.ComponentEngine].SchedulingPolicy.Affinity.PodAntiAffinity.
		RequiredDuringSchedulingIgnoredDuringExecution[0].LabelSelector)
}

// TestEmptyFollowsAbsence checks every group classified as following
// absence in topology.yaml: Sync gives {} exactly what it gives absence.
func TestEmptyFollowsAbsence(t *testing.T) {
	t.Parallel()

	withHidden := func(in *corev1alpha1.Instance) *corev1alpha1.Instance {
		in.Spec.Components[common.ComponentHidden] = corev1alpha1.ComponentSpec{Replicas: pointer.ToInt32(2)}
		return in
	}
	sizedEngine := func(in *corev1alpha1.Instance) *corev1alpha1.Instance {
		in.Spec.Components[common.ComponentEngine] = hiddenTestEngine()
		return in
	}
	resources := func(c *corev1alpha1.ComponentSpec) { c.Resources = &corev1.ResourceRequirements{} }
	storage := func(c *corev1alpha1.ComponentSpec) { c.Storage = &corev1alpha1.Storage{} }

	tests := []struct {
		name     string
		instance func() *corev1alpha1.Instance
		empty    func(*corev1alpha1.ComponentSpec)
	}{
		{"hidden resources", func() *corev1alpha1.Instance { return withHidden(minimalInstance("replicaSet")) }, resources},
		{"hidden storage", func() *corev1alpha1.Instance { return withHidden(minimalInstance("replicaSet")) }, storage},
		{"hidden resources, sized engine", func() *corev1alpha1.Instance {
			return withHidden(sizedEngine(minimalInstance("replicaSet")))
		}, resources},
		{"hidden storage, sized engine", func() *corev1alpha1.Instance {
			return withHidden(sizedEngine(minimalInstance("replicaSet")))
		}, storage},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			absent := synced(t, tt.instance())

			in := tt.instance()
			component := in.Spec.Components[common.ComponentHidden]
			tt.empty(&component)
			in.Spec.Components[common.ComponentHidden] = component

			assert.Equal(t, absent.Spec, synced(t, in).Spec)
		})
	}
}

// topologyDefaults reads the defaults: blocks of a topology.yaml, which
// provider-sdk drops from the provider spec until it compiles them.
func topologyDefaults(t *testing.T, topology string) map[string]corev1alpha1.ComponentSpec {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join("..", "..", "definition", "topologies", topology, "topology.yaml"))
	require.NoError(t, err)
	var file struct {
		Config struct {
			Components map[string]struct {
				Defaults *corev1alpha1.ComponentSpec `json:"defaults"`
			} `json:"components"`
		} `json:"config"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &file))

	defaults := map[string]corev1alpha1.ComponentSpec{}
	for name, component := range file.Config.Components {
		if component.Defaults != nil {
			defaults[name] = *component.Defaults
		}
	}
	return defaults
}

// uiDefaults reads the uiSchema defaultValues of a topology that set what a
// default applies to: replicas, CPU and memory limits, storage size and the
// number of shards. Hidden members are left out: their replicas default is a
// wizard-only convenience for the toggle, and their other fields follow
// absence. Quantities are written with their unit.
func uiDefaults(t *testing.T, topology string) map[string]any {
	t.Helper()

	spec := loadProviderSpec(t)
	require.NotNil(t, spec.UISchema)
	var schemas map[string]any
	require.NoError(t, yaml.Unmarshal(spec.UISchema.Raw, &schemas))

	sized := func(path string) bool {
		if path == "spec.topology.parameters.numShards" {
			return true
		}
		if !strings.HasPrefix(path, "spec.components.") || strings.HasPrefix(path, "spec.components.hidden.") {
			return false
		}
		for _, suffix := range []string{".replicas", ".resources.limits.cpu", ".resources.limits.memory", ".storage.size"} {
			if strings.HasSuffix(path, suffix) {
				return true
			}
		}
		return false
	}

	values := map[string]any{}
	var walk func(node any)
	walk = func(node any) {
		switch n := node.(type) {
		case map[string]any:
			path, _ := n["path"].(string)
			params, _ := n["fieldParams"].(map[string]any)
			if value, ok := params["defaultValue"]; ok && sized(path) {
				if n["uiType"] == "quantity" {
					unit, _ := params["unit"].(string)
					value = fmt.Sprintf("%v%s", value, unit)
				}
				values[path] = value
			}
			for _, child := range n {
				walk(child)
			}
		case []any:
			for _, child := range n {
				walk(child)
			}
		}
	}
	walk(schemas[topology])
	return values
}

// uiRequired lists the uiSchema paths of a topology that the form marks
// required, in any mode.
func uiRequired(t *testing.T, topology string) []string {
	t.Helper()

	spec := loadProviderSpec(t)
	require.NotNil(t, spec.UISchema)
	var schemas map[string]any
	require.NoError(t, yaml.Unmarshal(spec.UISchema.Raw, &schemas))

	var paths []string
	var walk func(node any)
	walk = func(node any) {
		switch n := node.(type) {
		case map[string]any:
			path, _ := n["path"].(string)
			if validation, ok := n["validation"].(map[string]any); ok && path != "" {
				rules := []any{validation}
				if modes, ok := validation["modes"].(map[string]any); ok {
					for _, mode := range modes {
						rules = append(rules, mode)
					}
				}
				for _, rule := range rules {
					if r, ok := rule.(map[string]any); ok && r["required"] == true {
						paths = append(paths, path)
					}
				}
			}
			for _, child := range n {
				walk(child)
			}
		case []any:
			for _, child := range n {
				walk(child)
			}
		}
	}
	walk(schemas[topology])
	require.NotEmpty(t, paths)
	return paths
}

// withValues is the Instance with each value set at its path.
func withValues(t *testing.T, in *corev1alpha1.Instance, values map[string]any) *corev1alpha1.Instance {
	t.Helper()

	object, err := runtime.DefaultUnstructuredConverter.ToUnstructured(in)
	require.NoError(t, err)
	for path, value := range values {
		if number, ok := value.(float64); ok {
			value = int64(number)
		}
		require.NoError(t, unstructured.SetNestedField(object, value, strings.Split(path, ".")...), path)
	}
	// The converter does not decode raw parameters from a map.
	params, found, err := unstructured.NestedMap(object, "spec", "topology", "parameters")
	require.NoError(t, err)
	unstructured.RemoveNestedField(object, "spec", "topology", "parameters")

	out := &corev1alpha1.Instance{}
	require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(object, out))
	if found {
		raw, err := json.Marshal(params)
		require.NoError(t, err)
		out.Spec.Topology.Parameters = &runtime.RawExtension{Raw: raw}
	}
	return out
}

// defaultPreset is the spec of the chart's default ClusterInstancePreset for
// the topology: the one whose values set default, which the chart labels
// openeverest.io/default-preset. There must be exactly one.
func defaultPreset(t *testing.T, topology string) map[string]any {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join("..", "..", "charts", "provider-percona-server-mongodb", "values.yaml"))
	require.NoError(t, err)
	var values struct {
		Presets []struct {
			Name    string         `json:"name"`
			Enabled bool           `json:"enabled"`
			Default bool           `json:"default"`
			Spec    map[string]any `json:"spec"`
		} `json:"presets"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &values))

	var found []map[string]any
	for _, preset := range values.Presets {
		if !preset.Enabled || !preset.Default {
			continue
		}
		got, _, _ := unstructured.NestedString(preset.Spec, "topology", "type")
		require.NotEmpty(t, got, "default preset %s names its topology", preset.Name)
		if got == topology {
			found = append(found, preset.Spec)
		}
	}
	require.Len(t, found, 1, "default presets for %s", topology)
	return found[0]
}

// presetInstance is the minimal Instance with the preset's spec, as the UI
// and the CLI write it.
func presetInstance(t *testing.T, preset map[string]any) *corev1alpha1.Instance {
	t.Helper()

	raw, err := json.Marshal(preset)
	require.NoError(t, err)
	in := minimalInstance("")
	in.Spec = corev1alpha1.InstanceSpec{}
	require.NoError(t, json.Unmarshal(raw, &in.Spec))
	return in
}

// isShape reports whether a uiSchema path sets the shape rather than the
// capacity of the Instance.
func isShape(path string) bool {
	return path == "spec.topology.parameters.numShards" || strings.HasSuffix(path, ".replicas")
}

// TestDefaultSourcesAgree checks that each value has one source. The Go
// fallbacks Sync applies to a minimal Instance, the defaults: blocks in
// topology.yaml and the shape defaultValues of the uiSchema must agree. The
// capacity defaultValues only pre-fill the form, and must equal the chart's
// default preset, which itself must be a valid Instance. Until provider-sdk
// derives them, nothing else keeps them together. The form must also not
// require a field whose absence is documented, or it can't edit an Instance
// that leaves it out.
func TestDefaultSourcesAgree(t *testing.T) {
	t.Parallel()

	wantUI := map[string][]string{
		"replicaSet": {
			"spec.components.engine.replicas",
			"spec.components.engine.resources.limits.cpu",
			"spec.components.engine.resources.limits.memory",
			"spec.components.engine.storage.size",
		},
		"sharded": {
			"spec.topology.parameters.numShards",
			"spec.components.engine.replicas",
			"spec.components.engine.resources.limits.cpu",
			"spec.components.engine.resources.limits.memory",
			"spec.components.engine.storage.size",
			"spec.components.configServer.replicas",
			"spec.components.configServer.resources.limits.cpu",
			"spec.components.configServer.resources.limits.memory",
			"spec.components.configServer.storage.size",
			"spec.components.proxy.replicas",
			"spec.components.proxy.resources.limits.cpu",
			"spec.components.proxy.resources.limits.memory",
		},
	}
	wantDefaults := map[string][]string{
		"replicaSet": {common.ComponentEngine, common.ComponentHidden, common.ComponentBackupAgent},
		"sharded":    {common.ComponentEngine, common.ComponentConfigServer, common.ComponentProxy, common.ComponentBackupAgent},
	}

	for _, topology := range topologies {
		t.Run(topology, func(t *testing.T) {
			t.Parallel()

			// Every optional component the defaults cover is present, with
			// nothing set, so its defaults have something to apply to.
			bare := func() *corev1alpha1.Instance {
				in := minimalInstance(topology)
				in.Spec.Components[common.ComponentBackupAgent] = corev1alpha1.ComponentSpec{}
				if topology == "replicaSet" {
					in.Spec.Components[common.ComponentHidden] = corev1alpha1.ComponentSpec{Replicas: pointer.ToInt32(2)}
				}
				return in
			}
			want := synced(t, bare()).Spec

			t.Run("defaults blocks", func(t *testing.T) {
				defaults := topologyDefaults(t, topology)
				assert.ElementsMatch(t, wantDefaults[topology], keys(defaults))
				for name, values := range defaults {
					// Capacity is never defaulted (spec 015, E1).
					assert.Nil(t, values.Storage, name)
					if name != common.ComponentBackupAgent {
						assert.Nil(t, values.Resources, name)
					}
				}

				in := bare()
				for name, values := range defaults {
					component := in.Spec.Components[name]
					merged := mergeComponent(t, component, values)
					in.Spec.Components[name] = merged
				}
				assert.Equal(t, want, synced(t, in).Spec)
			})

			t.Run("uiSchema shape defaultValues", func(t *testing.T) {
				values := uiDefaults(t, topology)
				assert.ElementsMatch(t, wantUI[topology], keys(values))

				shape := map[string]any{}
				for path, value := range values {
					if isShape(path) {
						shape[path] = value
					}
				}
				assert.Equal(t, want, synced(t, withValues(t, bare(), shape)).Spec)
			})

			t.Run("uiSchema capacity defaultValues are the default preset", func(t *testing.T) {
				preset := defaultPreset(t, topology)
				for path, value := range uiDefaults(t, topology) {
					got, found, err := unstructured.NestedFieldNoCopy(preset, strings.Split(strings.TrimPrefix(path, "spec."), ".")...)
					require.NoError(t, err, path)
					if !assert.True(t, found, "the default preset sets no %s", path) {
						continue
					}
					if quantity, ok := value.(string); ok {
						assertQuantity(t, quantity, resource.MustParse(fmt.Sprint(got)), path)
						continue
					}
					assert.Equal(t, fmt.Sprint(value), fmt.Sprint(got), path)
				}
			})

			t.Run("uiSchema requires no field that may be absent", func(t *testing.T) {
				for _, path := range uiRequired(t, topology) {
					// Absent resources ask for no limits, an absent storage
					// class is the cluster's default, and absent hidden
					// storage follows the engine.
					assert.False(t, strings.Contains(path, ".resources.") || strings.HasSuffix(path, ".storage.storageClass") ||
						strings.HasPrefix(path, "spec.components.hidden.storage."),
						"%s may be absent, so the form must not require it", path)
				}
			})

			t.Run("default preset is a valid Instance", func(t *testing.T) {
				in := presetInstance(t, defaultPreset(t, topology))
				res := NewPSMDBProviderInterface().Validate(controller.ValidationInput{Instance: in})
				assert.Empty(t, res.Errors)
			})
		})
	}
}

// mergeComponent sets every field defaults sets on the component, as
// declared defaults would.
func mergeComponent(t *testing.T, component, defaults corev1alpha1.ComponentSpec) corev1alpha1.ComponentSpec {
	t.Helper()
	base, err := json.Marshal(component)
	require.NoError(t, err)
	patch, err := json.Marshal(defaults)
	require.NoError(t, err)
	var merged, over map[string]any
	require.NoError(t, json.Unmarshal(base, &merged))
	require.NoError(t, json.Unmarshal(patch, &over))
	for k, v := range over {
		merged[k] = v
	}
	raw, err := json.Marshal(merged)
	require.NoError(t, err)
	out := corev1alpha1.ComponentSpec{}
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// dataPVC is a data volume of the operator's, holding size on class.
func dataPVC(name, component, size, class string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "mongod-data-" + name,
			Namespace: defaultsTestNamespace,
			Labels: map[string]string{
				"app.kubernetes.io/instance":  defaultsTestName,
				"app.kubernetes.io/component": component,
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: pointer.ToString(class),
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(size)},
			},
		},
		Status: corev1.PersistentVolumeClaimStatus{
			Capacity: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(size)},
		},
	}
}

func storageClass(name string, expands bool) *storagev1.StorageClass {
	return &storagev1.StorageClass{
		ObjectMeta:           metav1.ObjectMeta{Name: name},
		Provisioner:          "test",
		AllowVolumeExpansion: pointer.ToBool(expands),
	}
}

// TestStorageHeldAtTheVolumes checks that Sync never asks the operator for a
// size the volumes can't take, which it would revert forever, and reports
// what to set instead.
func TestStorageHeldAtTheVolumes(t *testing.T) {
	t.Parallel()

	cfgVolume := func(c *psmdbv1.PerconaServerMongoDB) *psmdbv1.VolumeSpec {
		return c.Spec.Sharding.ConfigsvrReplSet.VolumeSpec
	}
	engineVolume := func(c *psmdbv1.PerconaServerMongoDB) *psmdbv1.VolumeSpec {
		return c.Spec.Replsets[0].VolumeSpec
	}

	tests := []struct {
		name        string
		instance    func() *corev1alpha1.Instance
		objs        []client.Object
		volume      func(*psmdbv1.PerconaServerMongoDB) *psmdbv1.VolumeSpec
		want        string
		wantMessage string
	}{
		{
			name:     "growth on a class that can't expand volumes",
			instance: func() *corev1alpha1.Instance { return minimalInstance("sharded") },
			objs: []client.Object{
				dataPVC("minimal-cfg-0", "cfg", "10Gi", "local-path"),
				storageClass("local-path", false),
			},
			volume:      cfgVolume,
			want:        "10Gi",
			wantMessage: "set spec.components[configServer].storage.size to 10Gi",
		},
		{
			name:     "growth on a class that expands volumes",
			instance: func() *corev1alpha1.Instance { return minimalInstance("sharded") },
			objs: []client.Object{
				dataPVC("minimal-cfg-0", "cfg", "10Gi", "standard"),
				storageClass("standard", true),
			},
			volume: cfgVolume,
			want:   testStorage,
		},
		{
			name: "the size the volumes hold",
			instance: func() *corev1alpha1.Instance {
				in := minimalInstance("sharded")
				in.Spec.Components[common.ComponentConfigServer] = corev1alpha1.ComponentSpec{
					Storage: &corev1alpha1.Storage{Size: resource.MustParse("10Gi")},
				}
				return in
			},
			objs: []client.Object{
				dataPVC("minimal-cfg-0", "cfg", "10Gi", "local-path"),
				storageClass("local-path", false),
			},
			volume: cfgVolume,
			want:   "10Gi",
		},
		{
			name: "shrink without volume shrink",
			instance: func() *corev1alpha1.Instance {
				in := minimalInstance("replicaSet")
				in.Spec.Components[common.ComponentEngine] = corev1alpha1.ComponentSpec{
					Storage: &corev1alpha1.Storage{Size: resource.MustParse("10Gi")},
				}
				return in
			},
			objs:        []client.Object{dataPVC("minimal-rs0-0", "mongod", "25Gi", "standard")},
			volume:      engineVolume,
			want:        "25Gi",
			wantMessage: "set spec.components[engine].storage.size to 25Gi, or enable volume shrink",
		},
		{
			name: "shrink with volume shrink",
			instance: func() *corev1alpha1.Instance {
				in := minimalInstance("replicaSet")
				in.Spec.Components[common.ComponentEngine] = corev1alpha1.ComponentSpec{
					Storage: &corev1alpha1.Storage{Size: resource.MustParse("10Gi")},
				}
				in.Spec.Parameters = &runtime.RawExtension{Raw: []byte(`{"storageScaling":{"enableVolumeShrink":true}}`)}
				return in
			},
			objs:   []client.Object{dataPVC("minimal-rs0-0", "mongod", "25Gi", "standard")},
			volume: engineVolume,
			want:   "10Gi",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			psmdb := synced(t, tt.instance(), tt.objs...)
			assertStorage(t, tt.want, tt.volume(psmdb), tt.name)

			_, c := syncContext(t, tt.instance(), tt.objs...)
			holds, err := holdStorage(c, psmdb)
			require.NoError(t, err)
			if tt.wantMessage == "" {
				assert.Empty(t, holds)
				return
			}
			require.Len(t, holds, 1)
			assert.Equal(t, reasonStorageResizeRejected, holds[0].reason)
			assert.Contains(t, holds[0].message, tt.wantMessage)
		})
	}
}

// TestLegacyStorageWithoutSize checks the config servers of a sharded
// Instance stored before v2.0.0 without a storage size: Sync resizes none of
// their volumes, and reports the size to write.
//
// LEGACY (spec 015, E6; see legacyStorageSize): remove with the legacy path.
func TestLegacyStorageWithoutSize(t *testing.T) {
	t.Parallel()

	legacy := func() *corev1alpha1.Instance {
		in := minimalInstance("sharded")
		in.ResourceVersion = "42"
		in.Spec.Components[common.ComponentConfigServer] = corev1alpha1.ComponentSpec{
			Storage: &corev1alpha1.Storage{},
		}
		return in
	}

	tests := []struct {
		name string
		objs []client.Object
		want string
	}{
		{
			name: "volumes at an earlier release's fallback",
			objs: []client.Object{dataPVC("minimal-cfg-0", "cfg", legacySize, "local-path")},
			want: legacySize,
		},
		{
			name: "volumes grown since",
			objs: []client.Object{
				dataPVC("minimal-cfg-0", "cfg", "40Gi", "standard"),
				dataPVC("minimal-cfg-1", "cfg", "40Gi", "standard"),
			},
			want: "40Gi",
		},
		{
			name: "no volumes",
			want: legacySize,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			psmdb := synced(t, legacy(), tt.objs...)
			assertStorage(t, tt.want, psmdb.Spec.Sharding.ConfigsvrReplSet.VolumeSpec, "configServer")
			for _, rs := range psmdb.Spec.Replsets {
				assertStorage(t, testStorage, rs.VolumeSpec, rs.Name)
			}

			_, c := syncContext(t, legacy(), tt.objs...)
			holds, err := holdStorage(c, psmdb)
			require.NoError(t, err)
			require.Len(t, holds, 1)
			assert.Equal(t, reasonStorageSizeRequired, holds[0].reason)
			assert.Contains(t, holds[0].message, "set spec.components[configServer].storage.size to "+tt.want)
		})
	}
}
