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
	"maps"

	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	commonv1alpha1 "github.com/openeverest/openeverest/v2/api/common/v1alpha1"
	"github.com/openeverest/openeverest/v2/provider-runtime/controller"

	"github.com/openeverest/provider-percona-server-mongodb/internal/common"
)

// defaultSchedulingPolicy is the scheduling policy of the components that
// set none: v1's default pod scheduling policy, which prefers one pod per
// node and still schedules every pod on a single-node cluster. Its term
// names no pods: placePods fills in the component's own.
func defaultSchedulingPolicy() *commonv1alpha1.SchedulingPolicy {
	return &commonv1alpha1.SchedulingPolicy{
		Affinity: &corev1.Affinity{
			PodAntiAffinity: &corev1.PodAntiAffinity{
				PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{
					Weight:          1,
					PodAffinityTerm: corev1.PodAffinityTerm{TopologyKey: corev1.LabelHostname},
				}},
			},
		},
	}
}

// applyScheduling places the pods of every component of the cluster.
func applyScheduling(c *controller.Context, psmdb *psmdbv1.PerconaServerMongoDB) {
	components := c.Instance().Spec.Components
	for _, rs := range psmdb.Spec.Replsets {
		scheduleMultiAZ(&rs.MultiAZ, components[common.ComponentEngine].SchedulingPolicy, naming.MongodLabels(psmdb, rs))
		if rs.Hidden.Enabled {
			scheduleMultiAZ(&rs.Hidden.MultiAZ, components[common.ComponentHidden].SchedulingPolicy, naming.HiddenLabels(psmdb, rs))
		}
	}
	if !psmdb.Spec.Sharding.Enabled {
		return
	}
	// The operator uses "cfg" as both the replset name and the component label of config server pods.
	cfgLabels := naming.RSLabels(psmdb, &psmdbv1.ReplsetSpec{Name: psmdbv1.ConfigReplSetName})
	cfgLabels[naming.LabelKubernetesComponent] = psmdbv1.ConfigReplSetName
	scheduleMultiAZ(&psmdb.Spec.Sharding.ConfigsvrReplSet.MultiAZ, components[common.ComponentConfigServer].SchedulingPolicy, cfgLabels)
	scheduleMultiAZ(&psmdb.Spec.Sharding.Mongos.MultiAZ, components[common.ComponentProxy].SchedulingPolicy, naming.MongosLabels(psmdb))
}

// scheduleMultiAZ places one component's pods. The policy is atomic: unset,
// it is defaultSchedulingPolicy; set, it replaces it whole, so {} places the
// pods anywhere.
func scheduleMultiAZ(az *psmdbv1.MultiAZ, policy *commonv1alpha1.SchedulingPolicy, podLabels map[string]string) {
	if policy == nil {
		policy = defaultSchedulingPolicy()
	}
	// The operator's own anti-affinity applies whenever Advanced is unset,
	// so "none" turns it off.
	az.Affinity = &psmdbv1.PodAffinity{TopologyKey: new(psmdbv1.AffinityOff)}
	if policy.Affinity != nil {
		az.Affinity = &psmdbv1.PodAffinity{Advanced: withPodSelectors(policy.Affinity, podLabels)}
	}
	az.TopologySpreadConstraints = controller.TopologySpreadConstraints(policy, podLabels)
}

// withPodSelectors gives every pod (anti-)affinity term that selects no pods
// the component's own, the way topology spread constraints get them. A term
// without a selector matches no pod in Kubernetes, which no one means: a
// policy written once for every Instance, such as a default or a preset,
// can't name the pods of each.
func withPodSelectors(affinity *corev1.Affinity, podLabels map[string]string) *corev1.Affinity {
	out := affinity.DeepCopy()
	fill := func(term *corev1.PodAffinityTerm) {
		if term.LabelSelector == nil {
			term.LabelSelector = &metav1.LabelSelector{MatchLabels: maps.Clone(podLabels)}
		}
	}
	fillAll := func(required []corev1.PodAffinityTerm, preferred []corev1.WeightedPodAffinityTerm) {
		for i := range required {
			fill(&required[i])
		}
		for i := range preferred {
			fill(&preferred[i].PodAffinityTerm)
		}
	}
	if a := out.PodAffinity; a != nil {
		fillAll(a.RequiredDuringSchedulingIgnoredDuringExecution, a.PreferredDuringSchedulingIgnoredDuringExecution)
	}
	if a := out.PodAntiAffinity; a != nil {
		fillAll(a.RequiredDuringSchedulingIgnoredDuringExecution, a.PreferredDuringSchedulingIgnoredDuringExecution)
	}
	return out
}

// labelPods labels every component's pods so the runtime counts them into
// the Instance's status.components. The operator adds them to the pod
// templates only, never to the StatefulSet selectors.
func labelPods(c *controller.Context, psmdb *psmdbv1.PerconaServerMongoDB) {
	for _, rs := range psmdb.Spec.Replsets {
		rs.Labels = c.PodLabels(common.ComponentEngine)
		if rs.Hidden.Enabled {
			rs.Hidden.Labels = c.PodLabels(common.ComponentHidden)
		}
	}
	if !psmdb.Spec.Sharding.Enabled {
		return
	}
	psmdb.Spec.Sharding.ConfigsvrReplSet.Labels = c.PodLabels(common.ComponentConfigServer)
	psmdb.Spec.Sharding.Mongos.Labels = c.PodLabels(common.ComponentProxy)
}
