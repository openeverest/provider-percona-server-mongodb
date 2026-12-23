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
	"fmt"
	"testing"

	corev1alpha1 "github.com/openeverest/openeverest/v2/api/core/v1alpha1"
	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/stretchr/testify/assert"
)

func severityTestCluster(replsetSizes ...int32) *psmdbv1.PerconaServerMongoDB {
	cluster := &psmdbv1.PerconaServerMongoDB{}
	for i, size := range replsetSizes {
		cluster.Spec.Replsets = append(cluster.Spec.Replsets, &psmdbv1.ReplsetSpec{
			Name: fmt.Sprintf("rs%d", i),
			Size: size,
		})
	}
	return cluster
}

func severityTestShardedCluster(replsetSize, configsvrSize, mongosSize int32) *psmdbv1.PerconaServerMongoDB {
	cluster := severityTestCluster(replsetSize)
	cluster.Spec.Sharding = psmdbv1.Sharding{
		Enabled:          true,
		ConfigsvrReplSet: &psmdbv1.ReplsetSpec{Name: "cfg", Size: configsvrSize},
		Mongos:           &psmdbv1.MongosSpec{Size: mongosSize},
	}
	return cluster
}

func TestClusterRestartSeverity(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		live    *psmdbv1.PerconaServerMongoDB
		wantSev corev1alpha1.MaintenanceSeverity
	}{
		{name: "no cluster yet has no failover target", live: nil, wantSev: corev1alpha1.MaintenanceDowntime},
		{name: "no replica sets configured has no failover target", live: &psmdbv1.PerconaServerMongoDB{}, wantSev: corev1alpha1.MaintenanceDowntime},
		{name: "single-member replica set", live: severityTestCluster(1), wantSev: corev1alpha1.MaintenanceDowntime},
		{name: "three-member replica set", live: severityTestCluster(3), wantSev: corev1alpha1.MaintenanceRollingRestart},
		{name: "one of several replica sets is single-member", live: severityTestCluster(3, 1), wantSev: corev1alpha1.MaintenanceDowntime},
		{name: "sharded, all HA", live: severityTestShardedCluster(3, 3, 2), wantSev: corev1alpha1.MaintenanceRollingRestart},
		{name: "sharded, single-member config server", live: severityTestShardedCluster(3, 1, 2), wantSev: corev1alpha1.MaintenanceDowntime},
		{name: "sharded, single mongos pod", live: severityTestShardedCluster(3, 3, 1), wantSev: corev1alpha1.MaintenanceDowntime},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := clusterRestartSeverity(tt.live)
			assert.Equal(t, tt.wantSev, got)
		})
	}
}



