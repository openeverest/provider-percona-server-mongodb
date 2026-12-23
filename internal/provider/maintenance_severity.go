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
	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
)

// MaintenanceRollingRestart promises that connections merely blip and
// reconnect while members restart one at a time, with high availability
// preserved throughout (see api/core/v1alpha1.MaintenanceRollingRestart).
// That only holds when every replica set being rolled -- the engine's, and
// when sharding is enabled, the config server's -- has a second member up
// to take over while the first one restarts, and mongos has a second pod to
// keep routing while one restarts. With any of those running a single pod,
// that one instance restarting IS the outage: writes fail for as long as the
// pod takes to come back, which is exactly MaintenanceDowntime's "service
// unavailable for a window; writes pause until the action completes" -- so
// that is what gets reported instead, letting the owner weigh a real outage
// window rather than being told to expect a brief blip.
//
// clusterRestartSeverity classifies an action that rolls every component of
// the cluster together -- the crVersion bump and the mongodb_exporter
// sidecar image, both applied to every replica set, the config server and
// mongos in one pass -- read off the live cluster (not the desired spec a
// Sync in progress hasn't applied yet, since that's what will actually be
// rolled if the action proceeds this pass).
func clusterRestartSeverity(live *psmdbv1.PerconaServerMongoDB) controller.MaintenanceSeverity {
	if !hasFailoverTarget(live) {
		return controller.MaintenanceDowntime
	}
	return controller.MaintenanceRollingRestart
}

// hasFailoverTarget reports whether every component the action rolls has a
// second member to take over while the first restarts: every replica set
// (there is at least one, the engine's), and, when sharding is enabled, the
// config server replica set and mongos. No cluster yet, or no replica sets
// configured, counts as no failover target: Sync always sets at least one
// replica set once the cluster exists, so that state means we cannot
// confirm HA holds, and the no-failover-target case must be assumed rather
// than the best one.
func hasFailoverTarget(live *psmdbv1.PerconaServerMongoDB) bool {
	if live == nil || len(live.Spec.Replsets) == 0 {
		return false
	}
	for _, rs := range live.Spec.Replsets {
		if rs == nil || rs.Size <= 1 {
			return false
		}
	}
	if !live.Spec.Sharding.Enabled {
		return true
	}
	cfg := live.Spec.Sharding.ConfigsvrReplSet
	if cfg == nil || cfg.Size <= 1 {
		return false
	}
	mongos := live.Spec.Sharding.Mongos
	return mongos != nil && mongos.Size > 1
}

