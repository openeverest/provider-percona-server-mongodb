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
	"time"

	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	backupv1 "github.com/openeverest/openeverest/api/v2/backup/v1"
	commonv1 "github.com/openeverest/openeverest/api/v2/common/v1"
	oecorev1 "github.com/openeverest/openeverest/api/v2/core/v1"
	"github.com/openeverest/openeverest/provider-runtime/v2/controller"
)

var pitrBase = time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)

func mkPITRSource(offset time.Duration, restorable bool) pitrSource {
	src := pitrSource{completedAt: metav1.NewTime(pitrBase.Add(offset))}
	if restorable {
		t := metav1.NewTime(pitrBase.Add(offset + time.Hour))
		src.latestRestorableTime = &t
	}
	return src
}

func TestPITRWindow_NoBackups(t *testing.T) {
	t.Parallel()

	got := pitrWindow(nil, nil)
	require.NotNil(t, got)
	assert.Equal(t, oecorev1.PITRStateUnavailable, got.State)
	assert.Equal(t, pitrReasonNoBackups, got.Reason)
	assert.Nil(t, got.EarliestRestorableTime)
}

func TestPITRWindow_SpansAllBackups(t *testing.T) {
	t.Parallel()

	got := pitrWindow([]pitrSource{
		mkPITRSource(0, true),
		mkPITRSource(time.Hour, true),
		mkPITRSource(2*time.Hour, true),
	}, nil)

	require.NotNil(t, got)
	assert.Equal(t, oecorev1.PITRStateAvailable, got.State)
	// Earliest is the oldest backup's completion; latest comes from the newest.
	assert.Equal(t, pitrBase, got.EarliestRestorableTime.Time)
	assert.Equal(t, pitrBase.Add(3*time.Hour), got.LatestRestorableTime.Time)
}

// PBM refreshes latestRestorableTime on the newest backup, so in the interval
// before a brand-new backup has been stamped the maximum across all backups is
// the correct end of the window.
func TestPITRWindow_NewestBackupNotYetStamped(t *testing.T) {
	t.Parallel()

	got := pitrWindow([]pitrSource{
		mkPITRSource(0, true),
		mkPITRSource(time.Hour, false),
	}, nil)

	require.NotNil(t, got)
	assert.Equal(t, oecorev1.PITRStateAvailable, got.State)
	assert.Equal(t, pitrBase.Add(time.Hour), got.LatestRestorableTime.Time)
}

func TestPITRWindow_NoRestorableTimeYet(t *testing.T) {
	t.Parallel()

	got := pitrWindow([]pitrSource{
		mkPITRSource(0, false),
	}, nil)

	require.NotNil(t, got)
	assert.Equal(t, oecorev1.PITRStateUnavailable, got.State)
	assert.Equal(t, pitrReasonNoBackups, got.Reason)
	assert.Nil(t, got.LatestRestorableTime)
}

// A latestRestorableTime that ends before the first usable base is not a
// window: it is the tail of a stream this Instance cannot replay.
func TestPITRWindow_LatestBeforeEarliestBase(t *testing.T) {
	t.Parallel()

	src := mkPITRSource(time.Hour, false)
	before := metav1.NewTime(pitrBase)
	src.latestRestorableTime = &before

	got := pitrWindow([]pitrSource{src}, nil)

	require.NotNil(t, got)
	assert.Equal(t, oecorev1.PITRStateUnavailable, got.State)
	assert.Nil(t, got.EarliestRestorableTime)
}

// PBM stores no oplog after an in-place restore until a new backup completes.
func TestPITRWindow_StopsAtRestore(t *testing.T) {
	t.Parallel()

	restoredAt := metav1.NewTime(pitrBase.Add(90 * time.Minute))
	got := pitrWindow([]pitrSource{mkPITRSource(0, true)}, &restoredAt)

	require.NotNil(t, got)
	assert.Equal(t, oecorev1.PITRStateAvailable, got.State)
	assert.Equal(t, pitrReasonBackupRequired, got.Reason)
	assert.NotEmpty(t, got.Message)
	assert.Equal(t, pitrBase, got.EarliestRestorableTime.Time)
	assert.Equal(t, pitrBase.Add(time.Hour), got.LatestRestorableTime.Time)
}

func TestPITRWindow_RestartsAtFirstBackupAfterRestore(t *testing.T) {
	t.Parallel()

	restoredAt := metav1.NewTime(pitrBase.Add(90 * time.Minute))
	got := pitrWindow([]pitrSource{
		mkPITRSource(0, true),
		mkPITRSource(2*time.Hour, true),
		mkPITRSource(3*time.Hour, true),
	}, &restoredAt)

	require.NotNil(t, got)
	assert.Equal(t, oecorev1.PITRStateAvailable, got.State)
	assert.Equal(t, pitrReasonWindowAvailable, got.Reason)
	assert.Empty(t, got.Message)
	assert.Equal(t, pitrBase.Add(2*time.Hour), got.EarliestRestorableTime.Time)
	assert.Equal(t, pitrBase.Add(4*time.Hour), got.LatestRestorableTime.Time)
}

func TestLastRestoreCompletedAt(t *testing.T) {
	t.Parallel()

	mk := func(state backupv1.RestoreState, offset time.Duration) backupv1.Restore {
		at := metav1.NewTime(pitrBase.Add(offset))
		return backupv1.Restore{Status: backupv1.RestoreStatus{State: state, CompletedAt: &at}}
	}

	assert.Nil(t, lastRestoreCompletedAt(nil))
	got := lastRestoreCompletedAt([]backupv1.Restore{
		mk(backupv1.RestoreStateSucceeded, 2*time.Hour),
		mk(backupv1.RestoreStateSucceeded, time.Hour),
		mk(backupv1.RestoreStateFailed, 3*time.Hour),
	})
	require.NotNil(t, got)
	assert.Equal(t, pitrBase.Add(2*time.Hour), got.Time)
}

func TestPITRSources_IgnoresOperatorBackupsWithoutV2Backup(t *testing.T) {
	t.Parallel()

	v1Completed := metav1.NewTime(pitrBase)
	v1Latest := metav1.NewTime(pitrBase.Add(30 * time.Minute))
	v2Completed := metav1.NewTime(pitrBase.Add(time.Hour))
	v2Latest := metav1.NewTime(pitrBase.Add(2 * time.Hour))

	v1Only := psmdbv1.PerconaServerMongoDBBackup{
		ObjectMeta: metav1.ObjectMeta{Name: "v1-backup"},
		Spec: psmdbv1.PerconaServerMongoDBBackupSpec{
			ClusterName: "mongo-prod",
			StorageName: "minio-primary",
		},
		Status: psmdbv1.PerconaServerMongoDBBackupStatus{
			State:                psmdbv1.BackupStateReady,
			CompletedAt:          &v1Completed,
			LatestRestorableTime: &v1Latest,
		},
	}
	v2Op := psmdbv1.PerconaServerMongoDBBackup{
		ObjectMeta: metav1.ObjectMeta{Name: "op-name"},
		Status: psmdbv1.PerconaServerMongoDBBackupStatus{
			State:                psmdbv1.BackupStateReady,
			CompletedAt:          &v2Completed,
			LatestRestorableTime: &v2Latest,
		},
	}
	otherStorage := backupv1.Backup{
		ObjectMeta: metav1.ObjectMeta{Name: "other-storage"},
		Spec: backupv1.BackupSpec{
			StorageRef: commonv1.ObjectRef{Name: "minio-secondary"},
		},
		Status: backupv1.BackupStatus{
			State:       backupv1.BackupStateSucceeded,
			CompletedAt: &v1Completed,
		},
	}
	running := backupv1.Backup{
		ObjectMeta: metav1.ObjectMeta{Name: "running"},
		Spec: backupv1.BackupSpec{
			StorageRef: commonv1.ObjectRef{Name: "minio-primary"},
		},
		Status: backupv1.BackupStatus{State: backupv1.BackupStateRunning},
	}
	v2 := backupv1.Backup{
		ObjectMeta: metav1.ObjectMeta{Name: "v2-backup"},
		Spec: backupv1.BackupSpec{
			StorageRef: commonv1.ObjectRef{Name: "minio-primary"},
		},
		Status: backupv1.BackupStatus{
			State:       backupv1.BackupStateSucceeded,
			CompletedAt: &v2Completed,
			OperatorBackupRef: &commonv1.TypedObjectRef{
				Name: "op-name",
			},
		},
	}

	got := pitrSources([]backupv1.Backup{otherStorage, running, v2}, []psmdbv1.PerconaServerMongoDBBackup{v1Only, v2Op}, "minio-primary")

	require.Len(t, got, 1)
	assert.True(t, got[0].completedAt.Equal(&v2Completed))
	require.NotNil(t, got[0].latestRestorableTime)
	assert.True(t, got[0].latestRestorableTime.Equal(&v2Latest))
}

func TestSelectPITRBaseBackupNoBaseFails(t *testing.T) {
	t.Parallel()

	completed := metav1.NewTime(time.Date(2026, 12, 21, 13, 58, 10, 0, time.UTC))
	target := metav1.NewTime(time.Date(2026, 12, 21, 13, 57, 0, 0, time.UTC))
	instance := &oecorev1.Instance{ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: "ns"}}
	backup := &backupv1.Backup{
		ObjectMeta: metav1.ObjectMeta{Name: "v2-first", Namespace: "ns"},
		Spec: backupv1.BackupSpec{
			Origin: backupv1.BackupOrigin{
				Type:        backupv1.BackupOriginTypeInstance,
				InstanceRef: &commonv1.ObjectRef{Name: "db"},
			},
			StorageRef: commonv1.ObjectRef{Name: "s1"},
		},
		Status: backupv1.BackupStatus{
			State:       backupv1.BackupStateSucceeded,
			CompletedAt: &completed,
		},
	}

	scheme := runtime.NewScheme()
	require.NoError(t, backupv1.AddToScheme(scheme))
	require.NoError(t, oecorev1.AddToScheme(scheme))
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithIndex(&backupv1.Backup{}, controller.IndexBackupInstanceName, func(obj client.Object) []string {
			b := obj.(*backupv1.Backup)
			if b.Spec.Origin.InstanceRef == nil {
				return nil
			}
			return []string{b.Spec.Origin.InstanceRef.Name}
		}).
		WithObjects(instance, backup).
		Build()
	c := controller.NewContext(context.Background(), cl, instance, "percona-server-mongodb")

	base, exec := selectPITRBaseBackup(c, "ns", "db", "s1", &backupv1.DataSourcePointInTime{
		RecoveryTarget: backupv1.RecoveryTargetDate,
		Date:           &target,
		Source:         backupv1.StreamSource{StorageRef: commonv1.ObjectRef{Name: "s1"}},
	})

	assert.Nil(t, base)
	require.NotNil(t, exec)
	assert.Equal(t, backupv1.RestoreStateFailed, exec.State)
	assert.Contains(t, exec.Message, "No Succeeded backup")
	assert.Contains(t, exec.Message, target.UTC().Format(time.RFC3339))
}

// TestResolvePointInTimeSourceRestoreType checks that the recovery target
// reaches the PSMDB operator in its own spelling: it fails a restore of
// type "Date" with "undefined pitr restore type".
func TestResolvePointInTimeSourceRestoreType(t *testing.T) {
	t.Parallel()

	completed := metav1.NewTime(time.Date(2026, 12, 21, 13, 0, 0, 0, time.UTC))
	target := metav1.NewTime(time.Date(2026, 12, 21, 14, 0, 0, 0, time.FixedZone("CET", 3600)))
	instance := &oecorev1.Instance{ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: "ns"}}
	base := &backupv1.Backup{
		ObjectMeta: metav1.ObjectMeta{Name: "base", Namespace: "ns"},
		Spec: backupv1.BackupSpec{
			Origin: backupv1.BackupOrigin{
				Type:        backupv1.BackupOriginTypeInstance,
				InstanceRef: &commonv1.ObjectRef{Name: "db"},
			},
			StorageRef: commonv1.ObjectRef{Name: "s1"},
		},
		Status: backupv1.BackupStatus{
			State:       backupv1.BackupStateSucceeded,
			CompletedAt: &completed,
		},
	}
	scheme := runtime.NewScheme()
	require.NoError(t, backupv1.AddToScheme(scheme))
	require.NoError(t, oecorev1.AddToScheme(scheme))
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithIndex(&backupv1.Backup{}, controller.IndexBackupInstanceName, func(obj client.Object) []string {
			b := obj.(*backupv1.Backup)
			if b.Spec.Origin.InstanceRef == nil {
				return nil
			}
			return []string{b.Spec.Origin.InstanceRef.Name}
		}).
		WithObjects(instance, base).
		Build()
	c := controller.NewContext(context.Background(), cl, instance, "percona-server-mongodb")

	restore := func(target backupv1.RecoveryTarget, date *metav1.Time) *backupv1.Restore {
		return &backupv1.Restore{
			ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: "ns"},
			Spec: backupv1.RestoreSpec{
				InstanceRef: commonv1.ObjectRef{Name: "db"},
				DataSource: backupv1.DataSource{
					Type: backupv1.DataSourceTypePointInTime,
					PointInTime: &backupv1.DataSourcePointInTime{
						Source:         backupv1.StreamSource{StorageRef: commonv1.ObjectRef{Name: "s1"}},
						RecoveryTarget: target,
						Date:           date,
					},
				},
			},
		}
	}

	t.Run("Date", func(t *testing.T) {
		t.Parallel()
		got, spec, exec, err := resolvePointInTimeSource(c, restore(backupv1.RecoveryTargetDate, &target))
		require.NoError(t, err)
		assert.Empty(t, exec.State)
		require.NotNil(t, got)
		assert.Equal(t, "base", got.Name)
		require.NotNil(t, spec)
		assert.Equal(t, psmdbv1.PITRestoreTypeDate, spec.Type)
		require.NotNil(t, spec.Date)
		assert.Equal(t, time.UTC, spec.Date.Location())
		assert.True(t, spec.Date.Time.Time.Equal(target.Time))
	})

	t.Run("Latest", func(t *testing.T) {
		t.Parallel()
		got, spec, exec, err := resolvePointInTimeSource(c, restore(backupv1.RecoveryTargetLatest, nil))
		require.NoError(t, err)
		assert.Empty(t, exec.State)
		require.NotNil(t, got)
		require.NotNil(t, spec)
		assert.Equal(t, psmdbv1.PITRestoreTypeLatest, spec.Type)
		assert.Nil(t, spec.Date)
	})

	t.Run("unknown target fails the restore", func(t *testing.T) {
		t.Parallel()
		_, spec, exec, err := resolvePointInTimeSource(c, restore("Earliest", nil))
		require.NoError(t, err)
		assert.Nil(t, spec)
		assert.Equal(t, backupv1.RestoreStateFailed, exec.State)
		assert.Contains(t, exec.Message, `"Earliest"`)
	})
}
