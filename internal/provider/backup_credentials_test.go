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
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	backupv1 "github.com/openeverest/openeverest/api/v2/backup/v1"
	commonv1 "github.com/openeverest/openeverest/api/v2/common/v1"
	oecorev1 "github.com/openeverest/openeverest/api/v2/core/v1"
	"github.com/openeverest/openeverest/provider-runtime/v2/controller"
)

const (
	backupCredentialsTestBackup = "src-backup"
	backupCredentialsTestUID    = types.UID("backup-uid")
)

func backupCredentialsContext(t *testing.T, in *oecorev1.Instance, objs ...client.Object) *controller.Context {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, oecorev1.AddToScheme(scheme))
	require.NoError(t, backupv1.AddToScheme(scheme))
	require.NoError(t, psmdbv1.SchemeBuilder.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(append(objs, in)...).Build()
	return controller.NewContext(context.Background(), cl, in, "psmdb")
}

// backupCredentialsTestBackupOf is a Backup of the Instance source, created
// at created.
func backupCredentialsTestBackupOf(source string, created time.Time) *backupv1.Backup {
	return &backupv1.Backup{
		ObjectMeta: metav1.ObjectMeta{
			Name:              backupCredentialsTestBackup,
			Namespace:         "db",
			UID:               backupCredentialsTestUID,
			CreationTimestamp: metav1.NewTime(created),
		},
		Spec: backupv1.BackupSpec{
			Origin: backupv1.BackupOrigin{
				Type:        backupv1.BackupOriginTypeInstance,
				InstanceRef: &commonv1.ObjectRef{Name: source},
			},
			StorageRef: commonv1.ObjectRef{Name: "my-storage"},
		},
	}
}

// backupCredentialsTestSnapshot is a snapshot of the given password, owned
// by the Backup of UID owner.
func backupCredentialsTestSnapshot(password string, owner types.UID) *corev1.Secret {
	s := credentialsTestSecret(backupCredentialsSecret(backupCredentialsTestBackup), password)
	s.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: backupv1.GroupVersion.String(),
		Kind:       "Backup",
		Name:       backupCredentialsTestBackup,
		UID:        owner,
		Controller: new(true),
	}}
	return s
}

func TestBackupCredentialsSecret(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "src-backup-credentials-snapshot", backupCredentialsSecret("src-backup"))
	assert.NotEqual(t, credentialsSecret("src-backup"), backupCredentialsSecret("src-backup"))
}

func TestSnapshotBackupCredentials(t *testing.T) {
	t.Parallel()
	created := time.Now().Add(-time.Hour).Truncate(time.Second)
	users := credentialsSecret(credentialsTestInstance)
	withToken := credentialsTestSecret(users, "at-backup")
	withToken.Data[psmdbv1.PMMServerToken] = []byte("token")

	for name, tc := range map[string]struct {
		instanceCreated time.Time
		backupCreated   time.Time
		objs            []client.Object
		// password is what the snapshot holds afterwards, "" when there is
		// none.
		password string
	}{
		"a new Backup keeps the passwords it is taken with": {
			instanceCreated: created,
			backupCreated:   created.Add(time.Minute),
			objs:            []client.Object{withToken},
			password:        "at-backup",
		},
		"a Backup created in the same second as its Instance is its own": {
			instanceCreated: created,
			backupCreated:   created,
			objs:            []client.Object{credentialsTestSecret(users, "at-backup")},
			password:        "at-backup",
		},
		"an existing snapshot is never changed, even after a password change": {
			instanceCreated: created,
			backupCreated:   created.Add(time.Minute),
			objs: []client.Object{
				credentialsTestSecret(users, "rotated"),
				backupCredentialsTestSnapshot("at-backup", backupCredentialsTestUID),
			},
			password: "at-backup",
		},
		"a Backup older than its Instance belongs to an earlier Instance of the name": {
			instanceCreated: created,
			backupCreated:   created.Add(-time.Minute),
			objs:            []client.Object{credentialsTestSecret(users, "new-instance")},
		},
		"no users Secret yet: the next sync takes the snapshot": {
			instanceCreated: created,
			backupCreated:   created.Add(time.Minute),
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			in := &oecorev1.Instance{ObjectMeta: metav1.ObjectMeta{
				Name: credentialsTestInstance, Namespace: "db", CreationTimestamp: metav1.NewTime(tc.instanceCreated),
			}}
			backup := backupCredentialsTestBackupOf(credentialsTestInstance, tc.backupCreated)
			c := backupCredentialsContext(t, in, tc.objs...)

			require.NoError(t, snapshotBackupCredentials(c, backup, credentialsTestCluster(users)))

			got := &corev1.Secret{}
			err := c.Get(got, backupCredentialsSecret(backup.Name))
			if tc.password == "" {
				assert.True(t, apierrors.IsNotFound(err), "no snapshot is taken: %v", err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.password, string(got.Data[psmdbv1.EnvMongoDBDatabaseAdminPassword]))
			assert.NotContains(t, got.Data, psmdbv1.PMMServerToken, "the PMM token is not a database user")
			assert.Equal(t, corev1.SecretTypeOpaque, got.Type)
			assert.True(t, metav1.IsControlledBy(got, backup), "the snapshot is deleted with its Backup")
			ref := metav1.GetControllerOf(got)
			require.NotNil(t, ref)
			assert.Equal(t, "Backup", ref.Kind)
			assert.Equal(t, backupv1.GroupVersion.String(), ref.APIVersion)
			if ref.BlockOwnerDeletion != nil {
				assert.False(t, *ref.BlockOwnerDeletion, "the snapshot does not hold up the Backup's deletion")
			}
			require.NoError(t, snapshotBackupCredentials(c, backup, credentialsTestCluster(users)), "a second sync changes nothing")
		})
	}
}

func TestSyncBackupSnapshotsCredentials(t *testing.T) {
	t.Parallel()
	p := &PSMDBProvider{}
	backup := &backupv1.Backup{
		ObjectMeta: metav1.ObjectMeta{Name: "my-backup", Namespace: "db", UID: backupCredentialsTestUID},
		Spec:       backupv1.BackupSpec{StorageRef: commonv1.ObjectRef{Name: "my-storage"}},
	}
	psmdbBackup := &psmdbv1.PerconaServerMongoDBBackup{
		ObjectMeta: metav1.ObjectMeta{Name: "my-backup", Namespace: "db"},
		Status:     psmdbv1.PerconaServerMongoDBBackupStatus{State: psmdbv1.BackupStateReady},
	}
	// The cluster of backupSyncContext names no users Secret: it reads the
	// operator's default.
	c := backupSyncContext(t, psmdbBackup, credentialsTestSecret(operatorDefaultUsersSecret, "at-backup"))

	_, err := p.SyncBackup(c, backup)
	require.NoError(t, err)

	got := &corev1.Secret{}
	require.NoError(t, c.Get(got, backupCredentialsSecret("my-backup")))
	assert.Equal(t, "at-backup", string(got.Data[psmdbv1.EnvMongoDBDatabaseAdminPassword]))
	assert.True(t, metav1.IsControlledBy(got, backup))
}

func TestEnsureDataSourceCredentials(t *testing.T) {
	t.Parallel()
	const (
		source = "src"
		target = "restored"
	)
	created := time.Now().Add(-time.Hour).Truncate(time.Second)
	sourceUsers := credentialsSecret(source)
	targetUsers := credentialsSecret(target)

	for name, tc := range map[string]struct {
		objs []client.Object
		// password is what the target's users Secret holds afterwards, ""
		// when it doesn't exist.
		password string
		wantErr  string
	}{
		"the source Instance is gone: the Backup's snapshot is used": {
			objs:     []client.Object{backupCredentialsTestSnapshot("at-backup", backupCredentialsTestUID)},
			password: "at-backup",
		},
		"the source's passwords changed after the Backup: the snapshot wins": {
			objs: []client.Object{
				credentialsTestSecret(sourceUsers, "rotated"),
				backupCredentialsTestSnapshot("at-backup", backupCredentialsTestUID),
			},
			password: "at-backup",
		},
		"a Backup taken before snapshots: the source Instance's Secret is copied": {
			objs:     []client.Object{credentialsTestSecret(sourceUsers, "live")},
			password: "live",
		},
		"a Secret of the snapshot's name the Backup does not own is ignored": {
			objs: []client.Object{
				credentialsTestSecret(sourceUsers, "live"),
				backupCredentialsTestSnapshot("other", "another-backup-uid"),
			},
			password: "live",
		},
		"a Backup taken before snapshots, and the source Instance is gone": {
			wantErr: `source Instance credentials secret "src-credentials" not found, and Backup "src-backup" keeps no credentials of its own ("src-backup-credentials-snapshot")`,
		},
		"the target's Secret exists: left untouched": {
			objs: []client.Object{
				credentialsTestSecret(targetUsers, "provisioned"),
				backupCredentialsTestSnapshot("at-backup", backupCredentialsTestUID),
			},
			password: "provisioned",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			in := &oecorev1.Instance{
				ObjectMeta: metav1.ObjectMeta{Name: target, Namespace: "db"},
				Spec: oecorev1.InstanceSpec{DataSource: &backupv1.DataSource{
					Type:   backupv1.DataSourceTypeBackup,
					Backup: &backupv1.DataSourceBackup{BackupRef: commonv1.ObjectRef{Name: backupCredentialsTestBackup}},
				}},
			}
			objs := append([]client.Object{backupCredentialsTestBackupOf(source, created)}, tc.objs...)
			c := backupCredentialsContext(t, in, objs...)

			err := ensureDataSourceCredentials(c, targetUsers)
			if tc.wantErr != "" {
				var configErr *controller.DataSourceConfigError
				require.ErrorAs(t, err, &configErr)
				assert.Contains(t, configErr.Message, tc.wantErr)
			} else {
				require.NoError(t, err)
			}

			got := &corev1.Secret{}
			err = c.Get(got, targetUsers)
			if tc.password == "" {
				assert.True(t, apierrors.IsNotFound(err), "%s is not created: %v", targetUsers, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.password, string(got.Data[psmdbv1.EnvMongoDBDatabaseAdminPassword]))
			assert.Empty(t, got.OwnerReferences, "the new Instance's credentials are not deleted with the Backup")
		})
	}
}
