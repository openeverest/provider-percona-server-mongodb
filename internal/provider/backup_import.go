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
	"hash/fnv"
	"io"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	backupv1alpha1 "github.com/openeverest/openeverest/api/v2/backup/v1alpha1"
	"github.com/openeverest/openeverest/provider-runtime/v2/controller"

	"github.com/openeverest/provider-percona-server-mongodb/definition"
	"github.com/openeverest/provider-percona-server-mongodb/internal/openeverestcompat"
)

// pbmMetadataSuffix is the object-key suffix of the per-backup metadata
// documents written by Percona Backup for MongoDB.
const pbmMetadataSuffix = ".pbm.json"

// pbmStatusDone is the PBM backup status that marks a backup as complete and
// restorable. Only backups in this state are surfaced as importable.
const pbmStatusDone = "done"

// maxPBMMetaSize is the maximum size of a *.pbm.json metadata document.
// Give generous cap for *.pbm.json files which are a few KB each.
const maxPBMMetaSize = 1 << 20 // 1 MiB

// pbmBackupMeta is the Percona Backup for MongoDB's per-backup
// metadata document (<name>.pbm.json).
type pbmBackupMeta struct {
	// Status is the backup lifecycle state; only "done" is restorable.
	Status string `json:"status"`
	// StartTS is the backup start time in Unix seconds.
	StartTS int64 `json:"start_ts"`
	// LastTransitionTS is the Unix-seconds time of the last status transition;
	// for a "done" backup this is its completion time.
	LastTransitionTS int64 `json:"last_transition_ts"`
	// MongoDBVersion is the source server version (e.g. "8.0.12-4").
	MongoDBVersion string `json:"mongodb_version"`
	// Type is the PBM backup method ("logical" or "physical").
	Type string `json:"type"`
	// Replsets describes the backed-up replica sets. A config-server replset
	// (iscs=true) is only present when the source was a sharded cluster, so it
	// is what distinguishes a sharded source from a plain replica set.
	Replsets []pbmReplset `json:"replsets"`
}

// pbmReplset is a single replica-set entry in a PBM backup's metadata.
type pbmReplset struct {
	// IsConfigServer marks the sharded cluster's config-server replset; it is
	// absent/false for every replset in a plain replica-set backup.
	IsConfigServer bool `json:"iscs"`
}

// topologyFromReplsets infers the source deployment topology from a PBM
// backup's replsets: a config-server replset is only ever present in a sharded
// cluster, so its presence means "sharded" and its absence means a plain
// replica set.
func topologyFromReplsets(replsets []pbmReplset) string {
	for _, rs := range replsets {
		if rs.IsConfigServer {
			return string(definition.TopologyTypeSharded)
		}
	}

	return string(definition.TopologyTypeReplicaSet)
}

// ImportBackups implements controller.BackupImporter for PSMDB. It lists the
// BackupStorage, decodes PBM metadata document (*.pbm.json), keeps the
// backups PBM marks "done", and returns Backup CRs to create.
func (p *PSMDBProvider) ImportBackups(
	ctx context.Context,
	imp *backupv1alpha1.BackupImport,
	storage *backupv1alpha1.BackupStorage,
) (controller.BackupImportExecutionStatus, error) {
	l := log.FromContext(ctx).WithValues("backupImport", imp.Name, "storage", storage.Name)

	s3c, err := openeverestcompat.NewS3Client(ctx, p.client, storage)
	if err != nil {
		return controller.BackupImportExecutionStatus{}, fmt.Errorf("build S3 client: %w", err)
	}

	bucket := storage.Spec.Location.ObjectStore.Bucket
	// Backup paths are relative to the storage's location.
	var prefix string
	if storage.Spec.Location.ObjectStore.Prefix != "" {
		prefix = storage.Spec.Location.ObjectStore.Prefix + "/"
	}

	var backups []*backupv1alpha1.Backup

	paginator := s3.NewListObjectsV2Paginator(s3c, &s3.ListObjectsV2Input{
		Bucket: aws.String(bucket),
		Prefix: aws.String(prefix),
	})

	for paginator.HasMorePages() {
		page, perr := paginator.NextPage(ctx)
		if perr != nil {
			return controller.BackupImportExecutionStatus{}, fmt.Errorf("list objects in bucket %q: %w", bucket, perr)
		}

		for _, obj := range page.Contents {
			key := aws.ToString(obj.Key)
			if !strings.HasSuffix(key, pbmMetadataSuffix) {
				continue
			}

			data, err := getObject(ctx, s3c, bucket, key)
			if err != nil {
				return controller.BackupImportExecutionStatus{}, fmt.Errorf("read %q: %w", key, err)
			}

			backup, err := parsePBM(imp, strings.TrimPrefix(key, prefix), data)
			if err != nil {
				l.Error(err, "skipping unparseable PBM metadata", "key", key)

				continue
			}

			if backup == nil {
				continue
			}

			backups = append(backups, backup)
		}
	}

	l.Info("discovered PBM backups", "count", len(backups))
	return controller.BackupImportExecutionStatus{
		Backups: backups,
		State:   backupv1alpha1.BackupImportStateSucceeded,
	}, nil
}

// getObject reads the full contents of a single object from the bucket.
func getObject(ctx context.Context, s3c *s3.Client, bucket, key string) ([]byte, error) {
	resp, err := s3c.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck // read-only body close
	return io.ReadAll(io.LimitReader(resp.Body, maxPBMMetaSize))
}

// parsePBM decodes a single PBM metadata document and, when it describes a
// completed ("done") backup, builds the corresponding external Backup CR,
// carrying the import's classRef/storageRef and a deterministic name so
// re-running discovery never duplicates. It returns only successfully
// completed backups.
func parsePBM(imp *backupv1alpha1.BackupImport, key string, data []byte) (*backupv1alpha1.Backup, error) {
	var meta pbmBackupMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return nil, fmt.Errorf("unmarshal PBM metadata: %w", err)
	}
	if meta.Status != pbmStatusDone {
		return nil, nil
	}

	path := strings.TrimSuffix(key, pbmMetadataSuffix)

	backup := &backupv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      importBackupName(imp.Spec.StorageRef.Name, path),
			Namespace: imp.Namespace,
		},
		Spec: backupv1alpha1.BackupSpec{
			Origin: backupv1alpha1.BackupOrigin{
				Type: backupv1alpha1.BackupOriginTypeExternal,
				External: &backupv1alpha1.BackupOriginExternal{
					Path:        path,
					StartedAt:   metav1.Unix(meta.StartTS, 0),
					CompletedAt: metav1.Unix(meta.LastTransitionTS, 0),
					SourceMetadata: &backupv1alpha1.BackupSourceMetadata{
						EngineVersion: meta.MongoDBVersion,
						BackupType:    meta.Type,
						Topology:      topologyFromReplsets(meta.Replsets),
					},
				},
			},
			ClassRef:       imp.Spec.ClassRef,
			StorageRef:     imp.Spec.StorageRef,
			DeletionPolicy: backupv1alpha1.BackupDeletionPolicyRetain,
		},
	}

	return backup, nil
}

// importBackupName derives a deterministic Backup CR name from the (storage,
// path) pair so re-running discovery never creates duplicates. The name is
// "import-" followed by a 64-bit FNV-1a hash rendered as 16 hex digits, which
// is stable, DNS-safe, and collision-resistant for practical bucket sizes.
func importBackupName(storageName, path string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(storageName))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(path))
	return fmt.Sprintf("import-%016x", h.Sum64())
}
