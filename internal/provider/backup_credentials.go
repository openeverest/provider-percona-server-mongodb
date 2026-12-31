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
	"maps"

	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	backupv1 "github.com/openeverest/openeverest/api/v2/backup/v1"
	"github.com/openeverest/openeverest/provider-runtime/v2/controller"
)

// backupCredentialsDescriptionAnnotation tells whoever finds a Secret of
// backupCredentialsSecret why it is there.
const backupCredentialsDescriptionAnnotation = "psmdb.openeverest.io/description"

// backupCredentialsSecret names the Secret that keeps the database users'
// credentials a Backup was taken with: <backup>-credentials-snapshot. It
// does not end in -credentials, so it is never the users Secret of an
// Instance named after the Backup.
func backupCredentialsSecret(backup string) string {
	return backup + "-credentials-snapshot"
}

// snapshotBackupCredentials keeps the credentials of the database users
// with the Backup, in the Secret backupCredentialsSecret, before the
// Backup is taken.
//
// A PSMDB backup carries the database users, so a new Instance seeded from
// it must start with the same passwords. The Instance's users Secret
// cannot be relied on for that: the operator deletes it with the cluster
// unless the volumes are retained, and a password change after the backup
// makes it disagree with the backup. The snapshot is owned by the Backup,
// so it is deleted with it, and lives no longer than the data it unlocks.
//
// The snapshot is written once and never changed. A Backup created before
// its Instance was taken by an earlier Instance of the same name, whose
// passwords may be other ones, so none is written for it. The PMM token is
// left out: it is not a database user.
func snapshotBackupCredentials(c *controller.Context, backup *backupv1.Backup, psmdb *psmdbv1.PerconaServerMongoDB) error {
	if backup.CreationTimestamp.Before(&c.Instance().CreationTimestamp) {
		return nil
	}
	name := backupCredentialsSecret(backup.Name)
	err := c.Get(&corev1.Secret{}, name)
	if err == nil {
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("get backup credentials secret %q: %w", name, err)
	}

	users := &corev1.Secret{}
	usersName := readsUsersSecret(psmdb)
	if err := c.Get(users, usersName); err != nil {
		if apierrors.IsNotFound(err) {
			// The operator has not generated it yet; the next sync
			// takes the snapshot.
			return nil
		}
		return fmt.Errorf("get users secret %q: %w", usersName, err)
	}
	data := maps.Clone(users.Data)
	delete(data, psmdbv1.PMMServerToken)

	snapshot := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: backup.Namespace,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "everest",
			},
			Annotations: map[string]string{
				backupCredentialsDescriptionAnnotation: fmt.Sprintf(
					"Credentials of the database users of Instance %q when Backup %q was taken. "+
						"A new Instance restored from the Backup starts with them. Deleted with the Backup.",
					c.Name(), backup.Name),
			},
			// Not blocking the Backup's deletion: nothing is lost when the
			// garbage collector removes the snapshot after the Backup.
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion:         backupv1.GroupVersion.String(),
				Kind:               "Backup",
				Name:               backup.Name,
				UID:                backup.UID,
				Controller:         new(true),
				BlockOwnerDeletion: new(false),
			}},
		},
		Type: users.Type,
		Data: data,
	}
	if err := c.Client().Create(c.Context(), snapshot); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create backup credentials secret %q: %w", name, err)
	}
	return nil
}

// dataSourceBackupCredentials returns the credentials the Backup named by
// .spec.dataSource was taken with, nil when the data source is not a
// Backup or the Backup keeps none: one taken before the provider kept
// them, or an External one. A Secret of that name the Backup does not own
// is not its snapshot, and is ignored.
func dataSourceBackupCredentials(c *controller.Context) (*corev1.Secret, error) {
	ds := c.Instance().Spec.DataSource
	if ds == nil || ds.Type != backupv1.DataSourceTypeBackup || ds.Backup == nil || ds.Backup.BackupRef.Name == "" {
		return nil, nil
	}
	backup := &backupv1.Backup{}
	if err := c.Get(backup, ds.Backup.BackupRef.Name); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("get source Backup %q: %w", ds.Backup.BackupRef.Name, err)
	}
	name := backupCredentialsSecret(backup.Name)
	snapshot := &corev1.Secret{}
	if err := c.Get(snapshot, name); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("get backup credentials secret %q: %w", name, err)
	}
	if !metav1.IsControlledBy(snapshot, backup) {
		return nil, nil
	}
	return snapshot, nil
}
