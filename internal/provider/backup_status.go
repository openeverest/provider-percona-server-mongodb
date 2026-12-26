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
	"fmt"
	"sort"

	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	backupv1alpha1 "github.com/openeverest/openeverest/v2/api/backup/v1alpha1"
	corev1alpha1 "github.com/openeverest/openeverest/v2/api/core/v1alpha1"
	"github.com/openeverest/openeverest/v2/provider-runtime/controller"
)

// Reasons published on InstanceBackupStoragePITRStatus.
const (
	pitrReasonWindowAvailable = "WindowAvailable"
	pitrReasonNoBackups       = "NoRestorableBackup"
	// pitrReasonBackupRequired: the window is restorable, but it stopped moving
	// at the last in-place restore and needs a new backup to resume.
	pitrReasonBackupRequired = "BackupRequired"
)

var _ controller.InstanceBackupStatusReporter = (*PSMDBProvider)(nil)

// BackupStorageStatuses publishes the point-in-time recovery window observed on
// each PITR-enabled storage of the Instance.
func (p *PSMDBProvider) BackupStorageStatuses(c *controller.Context) ([]corev1alpha1.InstanceBackupStorageStatus, error) {
	backupCfg := c.Instance().Spec.Backup
	if backupCfg == nil || !backupCfg.Enabled {
		return nil, nil
	}

	list := &psmdbv1.PerconaServerMongoDBBackupList{}
	if err := c.List(list); err != nil {
		return nil, fmt.Errorf("list PSMDB backups: %w", err)
	}
	// The base selector (selectPITRBaseBackup) only sees v2 Backups of this
	// Instance. Adopted clusters keep v1 PerconaServerMongoDBBackups under the
	// same cluster and storage names; those are not a base PBM can replay from,
	// so they must not open the window.
	instanceBackups, err := c.BackupsForInstance()
	if err != nil {
		return nil, err
	}
	restores, err := c.RestoresForInstance()
	if err != nil {
		return nil, err
	}
	restoredAt := lastRestoreCompletedAt(restores)

	out := make([]corev1alpha1.InstanceBackupStorageStatus, 0, len(backupCfg.Storages))
	for _, s := range backupCfg.Storages {
		entry := corev1alpha1.InstanceBackupStorageStatus{Name: s.StorageRef.Name}
		if s.PITR != nil && s.PITR.Enabled {
			entry.PITR = pitrWindow(pitrSources(instanceBackups, list.Items, s.StorageRef.Name), restoredAt)
		}
		out = append(out, entry)
	}
	return out, nil
}

// enqueueOperatorBackupInstance maps a PerconaServerMongoDBBackup event to a
// reconcile request for the Instance named by spec.clusterName, so that status
// PBM stamps on operator backups reaches instance.status.backup.storages.
func enqueueOperatorBackupInstance() func(ctx context.Context, obj client.Object) []reconcile.Request {
	return func(_ context.Context, obj client.Object) []reconcile.Request {
		ub, ok := obj.(*psmdbv1.PerconaServerMongoDBBackup)
		if !ok || ub.Spec.ClusterName == "" {
			return nil
		}
		return []reconcile.Request{{
			NamespacedName: types.NamespacedName{
				Namespace: ub.Namespace,
				Name:      ub.Spec.ClusterName,
			},
		}}
	}
}

// enqueueBackupInstance maps a Backup event to a reconcile request for the
// Instance that produced it, so the recovery window moves as soon as a v2
// Backup succeeds. External backups have no instanceRef and are ignored.
func enqueueBackupInstance() func(ctx context.Context, obj client.Object) []reconcile.Request {
	return func(_ context.Context, obj client.Object) []reconcile.Request {
		b, ok := obj.(*backupv1alpha1.Backup)
		if !ok || b.Spec.Origin.InstanceRef == nil || b.Spec.Origin.InstanceRef.Name == "" {
			return nil
		}
		return []reconcile.Request{{
			NamespacedName: types.NamespacedName{
				Namespace: b.Namespace,
				Name:      b.Spec.Origin.InstanceRef.Name,
			},
		}}
	}
}

// pitrSource is one backup the PITR base selector can use, joined with the
// operator backup that carries PBM's latestRestorableTime.
type pitrSource struct {
	completedAt          metav1.Time
	latestRestorableTime *metav1.Time
}

// pitrSources returns Succeeded Backups of this Instance on one storage, oldest
// first. latestRestorableTime is copied from the matching operator backup; v2
// Backup status does not carry it. Operator backups with no v2 Backup, such as
// v1 backups left on an adopted cluster, are excluded.
func pitrSources(instanceBackups []backupv1alpha1.Backup, operatorBackups []psmdbv1.PerconaServerMongoDBBackup, storage string) []pitrSource {
	byName := make(map[string]psmdbv1.PerconaServerMongoDBBackup, len(operatorBackups))
	for i := range operatorBackups {
		byName[operatorBackups[i].Name] = operatorBackups[i]
	}

	var out []pitrSource
	for i := range instanceBackups {
		b := &instanceBackups[i]
		if b.Spec.StorageRef.Name != storage ||
			b.Status.State != backupv1alpha1.BackupStateSucceeded ||
			b.Status.CompletedAt == nil {
			continue
		}
		src := pitrSource{completedAt: *b.Status.CompletedAt}
		name := b.Name
		if ref := b.Status.OperatorBackupRef; ref != nil && ref.Name != "" {
			name = ref.Name
		}
		if op, ok := byName[name]; ok {
			src.latestRestorableTime = op.Status.LatestRestorableTime
		}
		out = append(out, src)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].completedAt.Before(&out[j].completedAt)
	})
	return out
}

// lastRestoreCompletedAt returns when the newest Succeeded in-place restore
// finished, nil when there was none.
func lastRestoreCompletedAt(restores []backupv1alpha1.Restore) *metav1.Time {
	var last *metav1.Time
	for i := range restores {
		st := &restores[i].Status
		if st.State != backupv1alpha1.RestoreStateSucceeded || st.CompletedAt == nil {
			continue
		}
		if last == nil || last.Before(st.CompletedAt) {
			last = st.CompletedAt
		}
	}
	return last
}

// pitrWindow derives the recovery window from the backups a point-in-time
// restore can actually use as a base.
//
// PSMDB does not report a window. PBM computes an oplog timeline with both a
// start and an end, but the operator persists only the end -- as
// status.latestRestorableTime on the newest backup -- and discards the start
// (see K8SPSMDB: updateLatestRestorableTime stores tl.End only). No gap signal
// is exposed on the CRD surface either, so the window is derived as:
//
//	earliest = completedAt of the oldest Succeeded Backup of this Instance
//	latest   = newest latestRestorableTime on those backups
//
// The latest is taken as the maximum across backups rather than off the newest
// backup only: PBM refreshes the newest backup, so older values are stale-lower
// and the maximum is equivalent, while staying correct in the interval before a
// brand-new backup has been stamped. A latest that has not reached the earliest
// base is not a window: nothing before that base can be replayed.
//
// An in-place restore ends the oplog stream: PBM stores nothing more until a
// new backup completes. Until then the window stays where the restore left it,
// and the entry asks for a backup. After that the window starts at the new
// backup, because the time between the two streams cannot be restored.
func pitrWindow(backups []pitrSource, restoredAt *metav1.Time) *corev1alpha1.InstanceBackupStoragePITRStatus {
	backupRequired := false
	if restoredAt != nil && len(backups) > 0 {
		first := sort.Search(len(backups), func(i int) bool {
			return restoredAt.Before(&backups[i].completedAt)
		})
		if first < len(backups) {
			backups = backups[first:]
		} else {
			backupRequired = true
		}
	}

	if len(backups) == 0 {
		return &corev1alpha1.InstanceBackupStoragePITRStatus{
			State:   corev1alpha1.PITRStateUnavailable,
			Reason:  pitrReasonNoBackups,
			Message: "No Succeeded backup of this Instance on this storage yet",
		}
	}

	var latest *metav1.Time
	for i := range backups {
		if t := backups[i].latestRestorableTime; t != nil && (latest == nil || t.After(latest.Time)) {
			latest = t
		}
	}

	earliest := backups[0].completedAt
	// PBM has not published an end at or after the first usable base, so
	// nothing is restorable by time even though a base exists.
	if latest == nil || latest.Before(&earliest) {
		return &corev1alpha1.InstanceBackupStoragePITRStatus{
			State:   corev1alpha1.PITRStateUnavailable,
			Reason:  pitrReasonNoBackups,
			Message: "Waiting for PBM to report a restorable time",
		}
	}

	window := &corev1alpha1.InstanceBackupStoragePITRStatus{
		EarliestRestorableTime: &earliest,
		LatestRestorableTime:   latest,
		State:                  corev1alpha1.PITRStateAvailable,
		Reason:                 pitrReasonWindowAvailable,
	}
	if backupRequired {
		window.Reason = pitrReasonBackupRequired
		window.Message = "Point-in-time recovery stopped at the last restore. Take a new backup to resume it"
	}
	return window
}
