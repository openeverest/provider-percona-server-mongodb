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

	backupv1alpha1 "github.com/openeverest/openeverest/v2/api/backup/v1alpha1"
	commonv1alpha1 "github.com/openeverest/openeverest/v2/api/common/v1alpha1"
	corev1alpha1 "github.com/openeverest/openeverest/v2/api/core/v1alpha1"
	"github.com/openeverest/openeverest/v2/provider-runtime/controller"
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
	assert.Equal(t, corev1alpha1.PITRStateUnavailable, got.State)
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
	assert.Equal(t, corev1alpha1.PITRStateAvailable, got.State)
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
	assert.Equal(t, corev1alpha1.PITRStateAvailable, got.State)
	assert.Equal(t, pitrBase.Add(time.Hour), got.LatestRestorableTime.Time)
}

func TestPITRWindow_NoRestorableTimeYet(t *testing.T) {
	t.Parallel()

	got := pitrWindow([]pitrSource{
		mkPITRSource(0, false),
	}, nil)

	require.NotNil(t, got)
	assert.Equal(t, corev1alpha1.PITRStateUnavailable, got.State)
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
	assert.Equal(t, corev1alpha1.PITRStateUnavailable, got.State)
	assert.Nil(t, got.EarliestRestorableTime)
}

// PBM stores no oplog after an in-place restore until a new backup completes.
func TestPITRWindow_StopsAtRestore(t *testing.T) {
	t.Parallel()

	restoredAt := metav1.NewTime(pitrBase.Add(90 * time.Minute))
	got := pitrWindow([]pitrSource{mkPITRSource(0, true)}, &restoredAt)

	require.NotNil(t, got)
	assert.Equal(t, corev1alpha1.PITRStateAvailable, got.State)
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
	assert.Equal(t, corev1alpha1.PITRStateAvailable, got.State)
	assert.Equal(t, pitrReasonWindowAvailable, got.Reason)
	assert.Empty(t, got.Message)
	assert.Equal(t, pitrBase.Add(2*time.Hour), got.EarliestRestorableTime.Time)
	assert.Equal(t, pitrBase.Add(4*time.Hour), got.LatestRestorableTime.Time)
}

func TestLastRestoreCompletedAt(t *testing.T) {
	t.Parallel()

	mk := func(state backupv1alpha1.RestoreState, offset time.Duration) backupv1alpha1.Restore {
		at := metav1.NewTime(pitrBase.Add(offset))
		return backupv1alpha1.Restore{Status: backupv1alpha1.RestoreStatus{State: state, CompletedAt: &at}}
	}

	assert.Nil(t, lastRestoreCompletedAt(nil))
	got := lastRestoreCompletedAt([]backupv1alpha1.Restore{
		mk(backupv1alpha1.RestoreStateSucceeded, 2*time.Hour),
		mk(backupv1alpha1.RestoreStateSucceeded, time.Hour),
		mk(backupv1alpha1.RestoreStateFailed, 3*time.Hour),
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
	otherStorage := backupv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{Name: "other-storage"},
		Spec: backupv1alpha1.BackupSpec{
			StorageRef: commonv1alpha1.ObjectRef{Name: "minio-secondary"},
		},
		Status: backupv1alpha1.BackupStatus{
			State:       backupv1alpha1.BackupStateSucceeded,
			CompletedAt: &v1Completed,
		},
	}
	running := backupv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{Name: "running"},
		Spec: backupv1alpha1.BackupSpec{
			StorageRef: commonv1alpha1.ObjectRef{Name: "minio-primary"},
		},
		Status: backupv1alpha1.BackupStatus{State: backupv1alpha1.BackupStateRunning},
	}
	v2 := backupv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{Name: "v2-backup"},
		Spec: backupv1alpha1.BackupSpec{
			StorageRef: commonv1alpha1.ObjectRef{Name: "minio-primary"},
		},
		Status: backupv1alpha1.BackupStatus{
			State:       backupv1alpha1.BackupStateSucceeded,
			CompletedAt: &v2Completed,
			OperatorBackupRef: &commonv1alpha1.TypedObjectRef{
				Name: "op-name",
			},
		},
	}

	got := pitrSources([]backupv1alpha1.Backup{otherStorage, running, v2}, []psmdbv1.PerconaServerMongoDBBackup{v1Only, v2Op}, "minio-primary")

	require.Len(t, got, 1)
	assert.True(t, got[0].completedAt.Equal(&v2Completed))
	require.NotNil(t, got[0].latestRestorableTime)
	assert.True(t, got[0].latestRestorableTime.Equal(&v2Latest))
}

func TestSelectPITRBaseBackupNoBaseFails(t *testing.T) {
	t.Parallel()

	completed := metav1.NewTime(time.Date(2026, 12, 21, 13, 58, 10, 0, time.UTC))
	target := metav1.NewTime(time.Date(2026, 12, 21, 13, 57, 0, 0, time.UTC))
	instance := &corev1alpha1.Instance{ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: "ns"}}
	backup := &backupv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{Name: "v2-first", Namespace: "ns"},
		Spec: backupv1alpha1.BackupSpec{
			Origin: backupv1alpha1.BackupOrigin{
				Type:        backupv1alpha1.BackupOriginTypeInstance,
				InstanceRef: &commonv1alpha1.ObjectRef{Name: "db"},
			},
			StorageRef: commonv1alpha1.ObjectRef{Name: "s1"},
		},
		Status: backupv1alpha1.BackupStatus{
			State:       backupv1alpha1.BackupStateSucceeded,
			CompletedAt: &completed,
		},
	}

	scheme := runtime.NewScheme()
	require.NoError(t, backupv1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1alpha1.AddToScheme(scheme))
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithIndex(&backupv1alpha1.Backup{}, controller.IndexBackupInstanceName, func(obj client.Object) []string {
			b := obj.(*backupv1alpha1.Backup)
			if b.Spec.Origin.InstanceRef == nil {
				return nil
			}
			return []string{b.Spec.Origin.InstanceRef.Name}
		}).
		WithObjects(instance, backup).
		Build()
	c := controller.NewContext(context.Background(), cl, instance, "percona-server-mongodb")

	base, exec := selectPITRBaseBackup(c, "ns", "db", "s1", &backupv1alpha1.DataSourcePointInTime{
		RecoveryTarget: backupv1alpha1.RecoveryTargetDate,
		Date:           &target,
		Source:         backupv1alpha1.StreamSource{StorageRef: commonv1alpha1.ObjectRef{Name: "s1"}},
	})

	assert.Nil(t, base)
	require.NotNil(t, exec)
	assert.Equal(t, backupv1alpha1.RestoreStateFailed, exec.State)
	assert.Contains(t, exec.Message, "No Succeeded backup")
	assert.Contains(t, exec.Message, target.UTC().Format(time.RFC3339))
}
