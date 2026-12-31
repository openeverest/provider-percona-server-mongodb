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
	"errors"
	"fmt"
	"hash/fnv"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AlekSi/pointer"
	"github.com/percona/percona-backup-mongodb/pbm/compress"
	"github.com/percona/percona-backup-mongodb/pbm/defs"
	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/util/numstr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	backupv1 "github.com/openeverest/openeverest/api/v2/backup/v1"
	commonv1 "github.com/openeverest/openeverest/api/v2/common/v1"
	oecorev1 "github.com/openeverest/openeverest/api/v2/core/v1"
	s3class "github.com/openeverest/openeverest/backupstorageclasses/v2/s3"
	"github.com/openeverest/openeverest/provider-runtime/v2/controller"

	"github.com/openeverest/provider-percona-server-mongodb/definition/backupclasses"
	perconabackupmongodb "github.com/openeverest/provider-percona-server-mongodb/definition/backupclasses/percona-backup-mongodb"
	"github.com/openeverest/provider-percona-server-mongodb/definition/components"
	"github.com/openeverest/provider-percona-server-mongodb/internal/common"
	"github.com/openeverest/provider-percona-server-mongodb/internal/openeverestcompat"
)

const (
	// psmdbDeleteBackupFinalizer is the PSMDB operator finalizer
	// that protects S3 storage during backup deletion.
	psmdbDeleteBackupFinalizer = "percona.com/delete-backup"

	// psmdbBackupAncestorLabel is the label key that PSMDB stamps on
	// PerconaServerMongoDBBackup objects produced by a scheduled task. The
	// value is the BackupTaskSpec.Name. Backups created on demand (no task)
	// do not carry this label. Mirrors `naming.LabelBackupAncestor` in the
	// PSMDB operator (kept as a string constant here to avoid pulling in the
	// operator's internal naming package).
	psmdbBackupAncestorLabel = "percona.com/backup-ancestor"

	// psmdbRestoreMetaRetryAnnotation records the UID of a
	// PerconaServerMongoDBRestore that failed because the operator missed a
	// PBM storage resync. That restore is deleted and created once more; a
	// later failure on a different UID is reported as failed.
	psmdbRestoreMetaRetryAnnotation = "psmdb.openeverest.io/restore-meta-retry"

	// externalBackupResyncAnnotation tracks a PBM resync of the storage that
	// holds an external backup, requested before the operator restore is
	// created. A restore resets PBM's backup list to the restored snapshot,
	// which does not contain a backup that lives under another prefix. The
	// value is "pending/<unix>" while that resync is in flight and "done"
	// once it has finished.
	externalBackupResyncAnnotation = "psmdb.openeverest.io/external-backup-resync"

	externalResyncPendingPrefix = "pending/"
	externalResyncDone          = "done"

	// backupClassName is the BackupClass the provider ships, defined in
	// definition/backupclasses.
	backupClassName = "percona-backup-mongodb"
)

// externalResyncSettle is how long to keep waiting after requesting a resync
// before treating a cluster with no resync annotation as finished. The
// operator may not have observed the request yet.
var externalResyncSettle = 5 * time.Second

// externalResyncStuck is how long percona.com/resync-in-progress may stay set
// after the request before it is treated as the operator's WaitForResync
// missing a resync that already finished. That wait gives up after 30s and
// leaves the annotation behind.
var externalResyncStuck = 45 * time.Second

// =============================================================================
// BACKUP SPEC — complete engine configuration built at Sync time
// =============================================================================

// backupAgentImage returns the PBM image of the Instance's version bundle, so
// a provider release with a newer PBM does not restart running instances. The
// runtime resolves versions only for components present on the Instance, and
// backups do not need the backupAgent component.
func backupAgentImage(spec *oecorev1.ProviderSpec, in *oecorev1.Instance) string {
	version := in.Spec.Components[common.ComponentBackupAgent].Version
	if version == "" {
		if bundle, err := controller.ResolveVersionBundle(spec, controller.EffectiveVersionBundleName(spec, in)); err == nil {
			version = bundle.Components[common.ComponentBackupAgent]
		}
	}
	if image := controller.GetImageForVersion(spec, common.ComponentBackupAgent, version); image != "" {
		return image
	}
	return controller.GetDefaultImageForComponent(spec, common.ComponentBackupAgent)
}

// buildBackupSpec returns the complete psmdbv1.BackupSpec that SyncPSMDB
// stamps onto every PerconaServerMongoDB in a single Apply call. The PSMDB
// operator requires Backup.Image to be set even when backups are disabled
// (the backup-agent image is referenced by the regular DB pods). When the
// Instance has .spec.backup enabled, this function also resolves storages,
// schedules, and the PITR flag so all backup-related fields are written
// together, avoiding the reconcile loop that would occur from multiple writes
// to the same engine CR.
func buildBackupSpec(c *controller.Context) (psmdbv1.BackupSpec, error) {
	spec, err := c.ProviderSpec()
	if err != nil {
		return psmdbv1.BackupSpec{}, fmt.Errorf("get provider spec: %w", err)
	}
	backupAgent := c.Instance().Spec.Components[common.ComponentBackupAgent]
	agentParams, err := decodeBackupAgentParameters(spec, backupAgent.Parameters)
	if err != nil {
		return psmdbv1.BackupSpec{}, &controller.BackupConfigError{
			Reason:  "BackupAgentParametersInvalid",
			Message: err.Error(),
		}
	}
	bs := psmdbv1.BackupSpec{
		Image: backupAgentImage(spec, c.Instance()),
		Configuration: psmdbv1.BackupConfig{
			BackupOptions: &psmdbv1.BackupOptions{
				Timeouts: &psmdbv1.BackupTimeouts{Starting: pointer.ToUint32(defaultBackupStartingTimeout)},
			},
		},
		Resources: backupAgentResources(backupAgent.Resources),
	}
	// These are PBM's "advanced" backup/restore settings for this Instance:
	// they apply to every backup and restore this Instance runs, not to a
	// single run, so they are configured once on the backupAgent component
	// rather than per schedule or per Backup/Restore CR.
	applyBackupAgentParamsToBackupOptions(bs.Configuration.BackupOptions, agentParams)
	if restoreOptions := buildRestoreOptionsFromBackupAgentParams(agentParams); restoreOptions != nil {
		bs.Configuration.RestoreOptions = restoreOptions
	}

	backupCfg := c.Instance().Spec.Backup
	if backupCfg == nil || !backupCfg.Enabled {
		return bs, nil
	}

	pitrSpec, err := buildPSMDBPITRSpec(backupCfg.Storages)
	if err != nil {
		return psmdbv1.BackupSpec{}, &controller.BackupConfigError{
			Reason:  "PITRConfigInvalid",
			Message: err.Error(),
		}
	}
	tasks, err := buildPSMDBTasks(backupCfg.Storages)
	if err != nil {
		return psmdbv1.BackupSpec{}, &controller.BackupConfigError{
			Reason:  "RetentionTypeUnsupported",
			Message: err.Error(),
		}
	}

	live, err := liveEngine(c)
	if err != nil {
		return psmdbv1.BackupSpec{}, err
	}
	storages, err := buildPSMDBStorages(c, live.Spec.Backup.Storages)
	if err != nil {
		return psmdbv1.BackupSpec{}, err
	}
	// Schedules, PITR and the main storage only reach the storages the engine
	// gets: a task naming a missing storage stops the operator's reconcile.
	rendered := make([]oecorev1.InstanceBackupStorage, 0, len(storages))
	for _, s := range backupCfg.Storages {
		if _, ok := storages[s.StorageRef.Name]; ok {
			rendered = append(rendered, s)
		}
	}
	mainName := selectMainStorageName(rendered)
	for name, s := range storages {
		s.Main = name == mainName
		storages[name] = s
	}
	tasks = slices.DeleteFunc(tasks, func(t psmdbv1.BackupTaskSpec) bool {
		_, ok := storages[t.StorageName]
		return !ok
	})
	pitrSpec.Enabled = pitrSpec.Enabled && slices.ContainsFunc(rendered, func(s oecorev1.InstanceBackupStorage) bool {
		return s.PITR != nil && s.PITR.Enabled
	})
	bs.Enabled = true
	bs.Storages = storages
	bs.Tasks = tasks
	bs.PITR = pitrSpec
	return bs, nil
}

// defaultBackupAgentResources are the resources of the backup-agent sidecar
// whose backupAgent component sets none: the minimum PBM needs to run
// reliably. A documented provider constant, not capacity chosen for the
// workload (spec 015, E2), so it is frozen from v2.0.0 GA: changing it
// restarts every cluster that relies on it.
var defaultBackupAgentResources = limits("300m", "1G")

// backupAgentResources returns the backup-agent sidecar's resources. The
// group is atomic like the others: {} asks for no limits, and a partial one
// is never completed from the default.
func backupAgentResources(resources *corev1.ResourceRequirements) corev1.ResourceRequirements {
	if resources == nil {
		resources = defaultBackupAgentResources.DeepCopy()
	}
	return mongodResources(resources)
}

// =============================================================================
// BACKUP CLASS PARAMETERS — decoding and applying PerconaBackupParameters,
// PerconaPITRParameters and PerconaRestoreParameters
// =============================================================================

// decodeBackupParameters unmarshals a Backup.spec.parameters or
// InstanceBackupSchedule.parameters payload into PerconaBackupParameters. A
// nil/empty payload decodes to the zero value, leaving engine defaults
// (type=logical, engine-default compression) in place.
func decodeBackupParameters(raw *runtime.RawExtension) (perconabackupmongodb.PerconaBackupParameters, error) {
	var params perconabackupmongodb.PerconaBackupParameters
	if raw == nil || raw.Raw == nil {
		return params, nil
	}
	if err := json.Unmarshal(raw.Raw, &params); err != nil {
		return params, fmt.Errorf("unmarshal backup parameters: %w", err)
	}
	return params, nil
}

// parseBackupParameters decodes Backup.spec.parameters and validates it
// against the resolved BackupClass's parametersSchema (the same schema the
// generated BackupClass manifest carries, e.g. the type/compressionType
// enums and the compressionLevel range), so a value the class does not
// support is rejected instead of silently falling back to engine defaults.
func parseBackupParameters(c *controller.Context, backup *backupv1.Backup) (perconabackupmongodb.PerconaBackupParameters, controller.BackupExecutionStatus, error) {
	var params perconabackupmongodb.PerconaBackupParameters
	raw := backup.Spec.Parameters
	if raw == nil || raw.Raw == nil {
		return params, controller.BackupExecutionStatus{}, nil
	}

	bc, err := c.BackupClass(backup.Spec.ClassRef.Name)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return params, controller.BackupExecutionStatus{
				State:   backupv1.BackupStatePending,
				Message: fmt.Sprintf("Waiting for BackupClass %q to exist", backup.Spec.ClassRef.Name),
			}, nil
		}
		return params, controller.BackupExecutionStatus{}, fmt.Errorf("get BackupClass %q: %w", backup.Spec.ClassRef.Name, err)
	}

	if err := bc.Spec.ParametersSchema.Validate(raw); err != nil {
		return params, controller.BackupExecutionStatus{
			State:   backupv1.BackupStateFailed,
			Message: fmt.Sprintf("Invalid parameters for BackupClass %q: %v", bc.Name, err),
		}, nil
	}

	if err := json.Unmarshal(raw.Raw, &params); err != nil {
		return params, controller.BackupExecutionStatus{}, fmt.Errorf("unmarshal backup parameters: %w", err)
	}
	return params, controller.BackupExecutionStatus{}, nil
}

// decodeRestoreParameters unmarshals a Restore.spec.parameters payload into
// PerconaRestoreParameters.
func decodeRestoreParameters(raw *runtime.RawExtension) (perconabackupmongodb.PerconaRestoreParameters, error) {
	var params perconabackupmongodb.PerconaRestoreParameters
	if raw == nil || raw.Raw == nil {
		return params, nil
	}
	if err := json.Unmarshal(raw.Raw, &params); err != nil {
		return params, fmt.Errorf("unmarshal restore parameters: %w", err)
	}
	return params, nil
}

// decodePITRParameters unmarshals an InstanceBackupStoragePITR.parameters
// payload into PerconaPITRParameters.
func decodePITRParameters(raw *runtime.RawExtension) (perconabackupmongodb.PerconaPITRParameters, error) {
	var params perconabackupmongodb.PerconaPITRParameters
	if raw == nil || raw.Raw == nil {
		return params, nil
	}
	if err := json.Unmarshal(raw.Raw, &params); err != nil {
		return params, fmt.Errorf("unmarshal PITR parameters: %w", err)
	}
	return params, nil
}

// decodeBackupAgentParameters validates the backupAgent component's
// .parameters payload (spec.components.backupAgent.parameters) against the
// schema the provider publishes for it (Provider.spec.components.backupAgent
// .parametersSchema, generated from components.BackupParameters -- e.g. the
// Minimum=1 constraints on numParallelCollections and friends), then
// unmarshals it into components.BackupParameters. These are "advanced" PBM
// settings for this Instance — such as NumParallelCollections — that apply
// to every backup or restore this Instance runs, as opposed to the
// per-schedule/per-run parameters in PerconaBackupParameters/PerconaRestoreParameters.
// A missing schema (e.g. in tests that build a bare Provider) skips
// validation rather than rejecting every payload.
func decodeBackupAgentParameters(spec *oecorev1.ProviderSpec, raw *runtime.RawExtension) (components.BackupParameters, error) {
	var params components.BackupParameters
	if raw == nil || raw.Raw == nil {
		return params, nil
	}
	if schema := spec.Components[common.ComponentBackupAgent].ParametersSchema; schema != nil {
		if err := schema.Validate(raw); err != nil {
			return params, fmt.Errorf("validate backupAgent parameters: %w", err)
		}
	}
	if err := json.Unmarshal(raw.Raw, &params); err != nil {
		return params, fmt.Errorf("unmarshal backupAgent parameters: %w", err)
	}
	return params, nil
}

// applyBackupAgentParamsToBackupOptions copies this Instance's "advanced"
// backup settings from components.BackupParameters onto dst (PBM's
// backup.* settings, applied via psmdbv1.BackupOptions). dst must be
// non-nil. Unset fields leave PBM's own defaults in place.
func applyBackupAgentParamsToBackupOptions(dst *psmdbv1.BackupOptions, params components.BackupParameters) {
	if params.NumParallelCollections != nil {
		dst.NumParallelCollections = int(*params.NumParallelCollections)
	}
	if params.BackupOplogSpanMin != nil {
		dst.OplogSpanMin = *params.BackupOplogSpanMin
	}
	if params.Priority != nil {
		dst.Priority = params.Priority
	}
}

// buildRestoreOptionsFromBackupAgentParams returns this Instance's
// "advanced" restore settings from components.BackupParameters as PBM's
// restore.* settings, or nil when none of them are set (leaving
// Configuration.RestoreOptions unset so PSMDB applies its own defaults).
func buildRestoreOptionsFromBackupAgentParams(params components.BackupParameters) *psmdbv1.RestoreOptions {
	if params.RestoreNumParallelCollections == nil &&
		params.RestoreBatchSize == nil &&
		params.RestoreNumInsertionWorkers == nil &&
		params.RestoreNumDownloadWorkers == nil &&
		params.RestoreMaxDownloadBufferMB == nil &&
		params.RestoreDownloadChunkMB == nil {
		return nil
	}
	out := &psmdbv1.RestoreOptions{}
	if params.RestoreNumParallelCollections != nil {
		out.NumParallelCollections = int(*params.RestoreNumParallelCollections)
	}
	if params.RestoreBatchSize != nil {
		out.BatchSize = int(*params.RestoreBatchSize)
	}
	if params.RestoreNumInsertionWorkers != nil {
		out.NumInsertionWorkers = int(*params.RestoreNumInsertionWorkers)
	}
	if params.RestoreNumDownloadWorkers != nil {
		out.NumDownloadWorkers = int(*params.RestoreNumDownloadWorkers)
	}
	if params.RestoreMaxDownloadBufferMB != nil {
		out.MaxDownloadBufferMb = int(*params.RestoreMaxDownloadBufferMB)
	}
	if params.RestoreDownloadChunkMB != nil {
		out.DownloadChunkMb = int(*params.RestoreDownloadChunkMB)
	}
	return out
}

// validateBackupScheduleParameters checks each storage's schedule
// .parameters against the BackupClass's ParametersSchema (the same schema
// Backup.spec.parameters is validated against in parseBackupParameters), and
// each storage's PITR .parameters against the BackupClass's
// ProviderManaged.PITRParametersSchema. Without this, an invalid value (e.g.
// a schedule's parameters.type of "foo") is not rejected until the operator
// CR itself fails PSMDB's own CRD enum validation, leaving the Instance
// stuck with a confusing BackupConfigured=False/ReconcileError instead of a
// clean admission-time rejection naming the offending field.
func validateBackupScheduleParameters(c *controller.Context) (field.ErrorList, error) {
	backupCfg := c.Instance().Spec.Backup
	if backupCfg == nil {
		return nil, nil
	}

	bc, err := c.BackupClassForInstance()
	if err != nil {
		if apierrors.IsNotFound(err) {
			// Missing BackupClass is surfaced elsewhere; nothing to validate against.
			return nil, nil
		}
		return nil, fmt.Errorf("get BackupClass for Instance: %w", err)
	}
	if bc == nil {
		return nil, nil
	}

	storagesPath := field.NewPath("spec", "backup", "storages")
	var errs field.ErrorList
	for i, st := range backupCfg.Storages {
		storagePath := storagesPath.Index(i)
		for j, s := range st.Schedules {
			if s.Parameters == nil || s.Parameters.Raw == nil {
				continue
			}
			if err := bc.Spec.ParametersSchema.Validate(s.Parameters); err != nil {
				errs = append(errs, field.Invalid(
					storagePath.Child("schedules").Index(j).Child("parameters"), "", err.Error(),
				))
			}
		}
		if st.PITR == nil || st.PITR.Parameters == nil || st.PITR.Parameters.Raw == nil {
			continue
		}
		if bc.Spec.ProviderManaged == nil || bc.Spec.ProviderManaged.PITRParametersSchema == nil {
			continue
		}
		if err := bc.Spec.ProviderManaged.PITRParametersSchema.Validate(st.PITR.Parameters); err != nil {
			errs = append(errs, field.Invalid(storagePath.Child("pitr", "parameters"), "", err.Error()))
		}
	}
	return errs, nil
}

// applyBackupParamsToTask copies the user-chosen type, compression and (for
// external/snapshot backups) VolumeSnapshotClass onto a scheduled backup
// task. Unset fields leave the operator's own defaults in place.
func applyBackupParamsToTask(dst *psmdbv1.BackupTaskSpec, params perconabackupmongodb.PerconaBackupParameters) {
	if params.Type != "" {
		dst.Type = defs.BackupType(params.Type)
	}
	if params.CompressionType != "" {
		dst.CompressionType = compress.CompressionType(params.CompressionType)
	}
	if params.CompressionLevel != nil {
		level := int(*params.CompressionLevel)
		dst.CompressionLevel = &level
	}
	if params.VolumeSnapshotClass != "" {
		vsc := params.VolumeSnapshotClass
		dst.VolumeSnapshotClass = &vsc
	}
}

// applyBackupParamsToBackup is applyBackupParamsToTask's counterpart for an
// on-demand PerconaServerMongoDBBackup.
func applyBackupParamsToBackup(dst *psmdbv1.PerconaServerMongoDBBackupSpec, params perconabackupmongodb.PerconaBackupParameters) {
	if params.Type != "" {
		dst.Type = defs.BackupType(params.Type)
	}
	if params.CompressionType != "" {
		dst.Compression = compress.CompressionType(params.CompressionType)
	}
	if params.CompressionLevel != nil {
		level := int(*params.CompressionLevel)
		dst.CompressionLevel = &level
	}
	if params.VolumeSnapshotClass != "" {
		vsc := params.VolumeSnapshotClass
		dst.VolumeSnapshotClass = &vsc
	}
}

// pitrStorage returns the single storage entry with PITR enabled, or nil when
// no storage has PITR enabled. PSMDB only supports a single PITR stream per
// cluster, so configuring more than one PITR-enabled storage is rejected as a
// configuration error.
func pitrStorage(storages []oecorev1.InstanceBackupStorage) (*oecorev1.InstanceBackupStorage, error) {
	var found *oecorev1.InstanceBackupStorage
	var names []string
	for i := range storages {
		s := &storages[i]
		if s.PITR != nil && s.PITR.Enabled {
			found = s
			names = append(names, s.StorageRef.Name)
		}
	}
	if len(names) > 1 {
		return nil, fmt.Errorf("PSMDB supports at most one PITR-enabled storage, got %d: %v", len(names), names)
	}
	return found, nil
}

// buildPSMDBPITRSpec translates the Instance's per-storage PITR configuration
// into the engine's cluster-global PITR spec. PSMDB supports a single PITR
// stream, so PITR is enabled when exactly one storage has it enabled.
//
// The PITR-enabled storage's .pitr.parameters (oplog span, oplog-only mode,
// compression), validated against the BackupClass's pitrParametersSchema, are
// applied onto the cluster-global spec; unset fields leave PBM's defaults.
func buildPSMDBPITRSpec(storages []oecorev1.InstanceBackupStorage) (psmdbv1.PITRSpec, error) {
	storage, err := pitrStorage(storages)
	if err != nil {
		return psmdbv1.PITRSpec{}, err
	}
	if storage == nil {
		return psmdbv1.PITRSpec{}, nil
	}

	params, err := decodePITRParameters(storage.PITR.Parameters)
	if err != nil {
		return psmdbv1.PITRSpec{}, fmt.Errorf("storage %q: %w", storage.StorageRef.Name, err)
	}

	spec := psmdbv1.PITRSpec{Enabled: true, OplogOnly: params.OplogOnly}
	if params.OplogSpanMin != "" {
		spec.OplogSpanMin = numstr.NumberString(params.OplogSpanMin)
	}
	if params.CompressionType != "" {
		spec.CompressionType = compress.CompressionType(params.CompressionType)
	}
	if params.CompressionLevel != nil {
		level := int(*params.CompressionLevel)
		spec.CompressionLevel = &level
	}
	return spec, nil
}

// =============================================================================
// BACKUPPROVIDER — runtime hooks for ProviderManaged BackupClasses
// =============================================================================

// buildPSMDBTasks flattens the per-storage schedule lists into the PSMDB
// operator's BackupTaskSpec list. Each task's StorageName is taken from the
// parent storage entry. Disabled schedules are still recorded (the operator
// honors the Enabled flag) so that toggling a schedule off does not lose its
// definition. An unset Retention means "keep all". The PSMDB operator only
// supports count-based retention, so time-based retention is rejected. Each
// schedule's .parameters (type, compression, volumeSnapshotClass) are applied
// onto the task; unset fields leave the operator's defaults.
func buildPSMDBTasks(storages []oecorev1.InstanceBackupStorage) ([]psmdbv1.BackupTaskSpec, error) {
	var out []psmdbv1.BackupTaskSpec
	for _, st := range storages {
		for _, s := range st.Schedules {
			task := psmdbv1.BackupTaskSpec{
				Name:        s.Name,
				Enabled:     s.Enabled,
				Schedule:    s.Cron,
				StorageName: st.StorageRef.Name,
			}
			params, err := decodeBackupParameters(s.Parameters)
			if err != nil {
				return nil, fmt.Errorf("schedule %q: %w", s.Name, err)
			}
			applyBackupParamsToTask(&task, params)
			if s.Retention != nil {
				if s.Retention.Type != oecorev1.BackupScheduleRetentionTypeCount {
					return nil, fmt.Errorf("schedule %q: %s retention is not supported by PSMDB, use %s", s.Name, s.Retention.Type, oecorev1.BackupScheduleRetentionTypeCount)
				}
				task.Retention = &psmdbv1.BackupTaskSpecRetention{
					Type:              psmdbv1.BackupTaskSpecRetentionTypeCount,
					Count:             int(*s.Retention.Count),
					DeleteFromStorage: true,
				}
			}
			out = append(out, task)
		}
	}
	return out, nil
}

// Mirror implements controller.BackupMirror. The runtime invokes Mirror once
// per PerconaServerMongoDBBackup event; returning a non-nil Backup causes the
// runtime to create it (idempotently). For on-demand backups (no task
// annotation) and for operator backups whose parent Instance is missing or
// owned by a different provider, Mirror returns nil to skip.
func (p *PSMDBProvider) Mirror(ctx context.Context, c client.Client, obj client.Object) (*backupv1.Backup, error) {
	ub, ok := obj.(*psmdbv1.PerconaServerMongoDBBackup)
	if !ok {
		return nil, nil
	}
	taskName := ub.Labels[psmdbBackupAncestorLabel]
	if taskName == "" {
		// On-demand backups originate from a Backup CR; no mirroring needed.
		return nil, nil
	}
	instance := &oecorev1.Instance{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: ub.Namespace, Name: ub.Spec.ClusterName}, instance); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("get parent Instance %q: %w", ub.Spec.ClusterName, err)
	}
	if instance.Spec.ProviderRef.Name != p.Name() {
		return nil, nil
	}
	if instance.Spec.Backup == nil || instance.Spec.Backup.ClassRef.Name == "" {
		return nil, nil
	}
	return &backupv1.Backup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ub.Name,
			Namespace: ub.Namespace,
		},
		Spec: backupv1.BackupSpec{
			Origin: backupv1.BackupOrigin{
				Type:        backupv1.BackupOriginTypeInstance,
				InstanceRef: &commonv1.ObjectRef{Name: ub.Spec.ClusterName},
			},
			ClassRef:     commonv1.ObjectRef{Name: instance.Spec.Backup.ClassRef.Name},
			StorageRef:   commonv1.ObjectRef{Name: ub.Spec.StorageName},
			ScheduleName: taskName,
		},
	}, nil
}

// OperatorBackupType implements controller.BackupMirror.
func (p *PSMDBProvider) OperatorBackupType() client.Object {
	return &psmdbv1.PerconaServerMongoDBBackup{}
}

// selectMainStorageName returns the name of the storage that should be
// designated as the PBM main storage. The PITR-enabled storage is always
// preferred because PSMDB requires PITR to write to the main storage. When no
// storage has PITR enabled the first entry in the slice is used as the
// fallback. An empty slice returns "".
func selectMainStorageName(storages []oecorev1.InstanceBackupStorage) string {
	for _, s := range storages {
		if s.PITR != nil && s.PITR.Enabled {
			return s.StorageRef.Name
		}
	}
	if len(storages) > 0 {
		return storages[0].StorageRef.Name
	}
	return ""
}

// buildPSMDBStorages renders the Instance's backup storages as the engine's
// storages, keyed by BackupStorage name, each writing under the Instance's
// path in its storage. An entry that must not or cannot be rendered keeps what
// the live engine has for it, and stays out while the engine has nothing.
func buildPSMDBStorages(
	c *controller.Context,
	live map[string]psmdbv1.BackupStorageSpec,
) (map[string]psmdbv1.BackupStorageSpec, error) {
	resolved, err := c.BackupStorages()
	if err != nil {
		return nil, err
	}
	out := make(map[string]psmdbv1.BackupStorageSpec, len(resolved))
	for _, s := range resolved {
		if s.Apply() {
			spec, err := psmdbStorage(c, s.Storage, s.Path)
			if err == nil {
				out[s.Name()] = spec
				continue
			}
			c.RejectBackupStorage(s.Name(), err)
		}
		if held, ok := live[s.Name()]; ok {
			out[s.Name()] = held
		}
	}
	extra, err := externalRestoreStorages(c)
	if err != nil {
		return nil, err
	}
	for name, spec := range extra {
		if _, exists := out[name]; exists || backupPrefixCovered(out, storagePrefix(spec)) {
			continue
		}
		out[name] = spec
	}
	return out, nil
}

// psmdbStorage renders an s3 BackupStorage as a PBM storage writing under
// prefix in its bucket. Amazon S3 uses PBM's s3 type; S3-compatible stores,
// and a custom CA which the s3 type cannot carry, use its minio type.
func psmdbStorage(c *controller.Context, bs *backupv1.BackupStorage, prefix string) (psmdbv1.BackupStorageSpec, error) {
	s3, _, err := openeverestcompat.BackupStorageS3(c, bs)
	if err != nil {
		return psmdbv1.BackupStorageSpec{}, err
	}
	implementation := s3.EffectiveImplementation()
	if implementation == s3class.ImplementationGCS {
		return psmdbv1.BackupStorageSpec{}, fmt.Errorf("PBM cannot use GCS through its S3 client: %w", controller.ErrImplementationUnsupported)
	}
	tls, err := c.BackupStorageTLS(bs, backupclasses.TLSSupport(backupClassName, s3class.ClassName))
	if err != nil {
		return psmdbv1.BackupStorageSpec{}, err
	}
	// PBM reads the AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY of the storage's Secret.
	credentials := bs.Spec.Authentication.CredentialsSecretRef.Name

	if implementation == s3class.ImplementationAWS && tls.CASecretKeyRef == nil {
		return psmdbv1.BackupStorageSpec{
			Type: psmdbv1.BackupStorageS3,
			S3: psmdbv1.BackupStorageS3Spec{
				Bucket:                bs.Spec.Location.ObjectStore.Bucket,
				Prefix:                prefix,
				Region:                s3.Region,
				EndpointURL:           s3.EndpointURL,
				CredentialsSecret:     credentials,
				InsecureSkipTLSVerify: tls.InsecureSkipVerify,
				ForcePathStyle:        &s3.ForcePathStyle,
			},
		}, nil
	}

	endpoint, err := s3.Endpoint()
	if err != nil {
		return psmdbv1.BackupStorageSpec{}, err
	}
	spec := psmdbv1.BackupStorageSpec{
		Type: psmdbv1.BackupStorageMinio,
		Minio: psmdbv1.BackupStorageMinioSpec{
			Bucket: bs.Spec.Location.ObjectStore.Bucket,
			Prefix: prefix,
			Region: s3.Region,
			// The minio client takes host:port and the scheme as Secure.
			EndpointURL:           endpoint.HostPort(),
			Secure:                endpoint.Secure,
			CredentialsSecret:     credentials,
			InsecureSkipTLSVerify: tls.InsecureSkipVerify,
			ForcePathStyle:        &s3.ForcePathStyle,
		},
	}
	if ref := tls.CASecretKeyRef; ref != nil {
		spec.Minio.CABundle = &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: ref.Name},
			Key:                  ref.Key,
		}
	}
	return spec, nil
}

// SyncBackup creates or updates a PerconaServerMongoDBBackup that references
// the operator-registered storage matching backup.spec.storageRef.name, then
// maps operator status into the BackupExecutionStatus the runtime expects.
// backup.spec.parameters (type, compression, volumeSnapshotClass) are applied
// onto the operator backup; unset fields leave the operator's defaults.
// It keeps the database users' credentials with the Backup
// (snapshotBackupCredentials), so the Backup can seed a new Instance after
// its own Instance is gone.
//
// A finished Backup whose operator backup has disappeared is never
// recreated; the Backup CR is deleted instead.
func (p *PSMDBProvider) SyncBackup(c *controller.Context, backup *backupv1.Backup) (controller.BackupExecutionStatus, error) {
	params, exec, err := parseBackupParameters(c, backup)
	if err != nil {
		return controller.BackupExecutionStatus{}, err
	}
	if exec.State != "" {
		return exec, nil
	}

	psmdb := &psmdbv1.PerconaServerMongoDB{}
	if err := c.Get(psmdb, c.Name()); err != nil {
		if apierrors.IsNotFound(err) {
			return controller.BackupExecutionStatus{
				State:   backupv1.BackupStatePending,
				Message: "Waiting for PerconaServerMongoDB cluster to exist",
			}, nil
		}
		return controller.BackupExecutionStatus{}, fmt.Errorf("get PSMDB: %w", err)
	}

	// The storage name on the PSMDB cluster matches the BackupStorage CR name
	// on the Instance and on the Backup CR. Reject up-front if the user pointed
	// at a storage the cluster doesn't know about.
	if _, ok := psmdb.Spec.Backup.Storages[backup.Spec.StorageRef.Name]; !ok {
		return controller.BackupExecutionStatus{
			State:   backupv1.BackupStatePending,
			Message: fmt.Sprintf("Waiting for storage %q to be registered on PSMDB cluster", backup.Spec.StorageRef.Name),
		}, nil
	}

	psmdbBackup := &psmdbv1.PerconaServerMongoDBBackup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      backup.Name,
			Namespace: backup.Namespace,
		},
	}

	if err := c.Get(psmdbBackup, backup.Name); err != nil {
		if !apierrors.IsNotFound(err) {
			return controller.BackupExecutionStatus{}, fmt.Errorf("get PSMDB backup: %w", err)
		}
		// Already finished and now gone: do not recreate it, delete the
		// Backup CR instead of reporting it as if it never ran.
		if backup.Status.OperatorBackupRef != nil &&
			(backup.Status.State == backupv1.BackupStateSucceeded || backup.Status.State == backupv1.BackupStateFailed) {
			if derr := c.Delete(backup); derr != nil {
				return controller.BackupExecutionStatus{}, fmt.Errorf("delete pruned Backup: %w", derr)
			}
			return controller.BackupExecutionStatus{
				OperatorBackupRef: backup.Status.OperatorBackupRef,
				State:             backup.Status.State,
				Message:           backup.Status.Message,
				StartedAt:         backup.Status.StartedAt,
				CompletedAt:       backup.Status.CompletedAt,
			}, nil
		}
		// Enabling backups adds the backup-agent container, which the operator
		// rolls out with SmartUpdate. SmartUpdate waits for running backups, and
		// a backup requested before the rollout waits for the agent, so the two
		// deadlock. Request the backup only once the cluster has rolled out.
		if !psmdbRolledOut(psmdb) {
			return controller.BackupExecutionStatus{
				State:   backupv1.BackupStatePending,
				Message: "Waiting for the PerconaServerMongoDB cluster to apply its latest configuration",
			}, nil
		}
	}

	// Before the backup is requested, so the snapshot holds the passwords
	// it is taken with.
	if err := snapshotBackupCredentials(c, backup, psmdb); err != nil {
		return controller.BackupExecutionStatus{}, err
	}

	if _, err := controllerutil.CreateOrUpdate(c.Context(), c.Client(), psmdbBackup, func() error {
		psmdbBackup.Spec.ClusterName = c.Name()
		psmdbBackup.Spec.StorageName = backup.Spec.StorageRef.Name
		applyBackupParamsToBackup(&psmdbBackup.Spec, params)
		controllerutil.AddFinalizer(psmdbBackup, psmdbDeleteBackupFinalizer)
		return controllerutil.SetControllerReference(backup, psmdbBackup, c.Client().Scheme())
	}); err != nil {
		return controller.BackupExecutionStatus{}, fmt.Errorf("create or update PSMDB backup: %w", err)
	}

	exec = controller.BackupExecutionStatus{
		OperatorBackupRef: &commonv1.TypedObjectRef{
			Group: psmdbv1.SchemeGroupVersion.Group,
			Kind:  "PerconaServerMongoDBBackup",
			Name:  psmdbBackup.Name,
		},
		StartedAt: psmdbBackup.Status.StartAt,
	}
	switch psmdbBackup.Status.State {
	case psmdbv1.BackupStateReady:
		exec.State = backupv1.BackupStateSucceeded
		exec.CompletedAt = psmdbBackup.Status.CompletedAt
	case psmdbv1.BackupStateError:
		exec.State = backupv1.BackupStateFailed
		exec.Message = psmdbBackup.Status.Error
	case psmdbv1.BackupStateRequested, psmdbv1.BackupStateRunning, psmdbv1.BackupStateWaiting:
		exec.State = backupv1.BackupStateRunning
	default:
		exec.State = backupv1.BackupStatePending
	}
	return exec, nil
}

// psmdbRolledOut reports whether the operator has applied the cluster's latest
// spec and the cluster is ready, e.g. backup agents are running after backups
// were enabled.
func psmdbRolledOut(psmdb *psmdbv1.PerconaServerMongoDB) bool {
	return psmdb.Status.ObservedGeneration == psmdb.Generation && psmdb.Status.State == psmdbv1.AppStateReady
}

// SyncRestore creates or updates a PerconaServerMongoDBRestore that points at
// the operator backup the Restore's data source resolves to: the mirror of the
// named Backup CR for type Backup, or the base backup selected for the stream
// for type PointInTime (PBM replays the oplog forward from it).
//
// Two cases are handled:
//
//   - Same-cluster restore (source Backup.spec.origin.instanceRef.name == this
//     Instance): the operator backup lives on the same PSMDB cluster, so we
//     set .spec.backupName to its name.
//   - Cross-cluster restore (e.g. seeding a new Instance from another
//     Instance's Backup via .spec.dataSource): the source operator backup
//     belongs to a different PSMDB CR. The PSMDB operator cannot resolve it
//     by name on this cluster, so we copy its .status into
//     .spec.backupSource, which records where the source wrote it.
func (p *PSMDBProvider) SyncRestore(c *controller.Context, restore *backupv1.Restore) (controller.RestoreExecutionStatus, error) {
	if finished, err := finishedRestoreStatus(c, restore); err != nil {
		return controller.RestoreExecutionStatus{}, err
	} else if finished != nil {
		return *finished, nil
	}

	sourceBackup, desiredPITR, exec, err := resolveRestoreSource(c, restore)
	if err != nil {
		return controller.RestoreExecutionStatus{}, err
	}
	if sourceBackup == nil {
		return exec, nil
	}

	restoreParams, err := decodeRestoreParameters(restore.Spec.Parameters)
	if err != nil {
		return controller.RestoreExecutionStatus{}, fmt.Errorf("decode restore parameters: %w", err)
	}

	operatorBackupName := sourceBackup.Name
	if sourceBackup.Status.OperatorBackupRef != nil && sourceBackup.Status.OperatorBackupRef.Name != "" {
		operatorBackupName = sourceBackup.Status.OperatorBackupRef.Name
	}

	var externalSource *psmdbv1.PerconaServerMongoDBBackupStatus
	var sourceOpBackup *psmdbv1.PerconaServerMongoDBBackup
	var crossCluster bool

	external := sourceBackup.Spec.Origin.Type == backupv1.BackupOriginTypeExternal

	switch sourceBackup.Spec.Origin.Type {
	case backupv1.BackupOriginTypeExternal:
		// External backups reference data already sitting in a BackupStorage;
		// there is no PerconaServerMongoDBBackup to resolve by name.
		// Build the restore's BackupSource directly from the storage
		// descriptor and external path.
		externalSource, exec, err = buildExternalBackupSource(c, sourceBackup)
		if err != nil {
			return controller.RestoreExecutionStatus{}, err
		}

		if externalSource == nil {
			return exec, nil
		}
		// A previous restore resets PBM's backup list. Load this backup's
		// prefix back into that list before the operator validates it.
		if exec, wait, err := resyncExternalBackup(c, restore, externalSource); err != nil || wait {
			return exec, err
		}

	case backupv1.BackupOriginTypeInstance:
		// Detect cross-cluster restores. When the source Backup was produced by a
		// different live Instance, fetch its PerconaServerMongoDBBackup so we can copy
		// the destination/storage spec into Spec.BackupSource.
		crossCluster = sourceBackup.Spec.Origin.InstanceRef != nil &&
			sourceBackup.Spec.Origin.InstanceRef.Name != c.Name()
		if crossCluster {
			sourceOpBackup = &psmdbv1.PerconaServerMongoDBBackup{}
			if err := c.Get(sourceOpBackup, operatorBackupName); err != nil {
				if apierrors.IsNotFound(err) {
					return controller.RestoreExecutionStatus{
						State:   backupv1.RestoreStatePending,
						Message: fmt.Sprintf("waiting for source PerconaServerMongoDBBackup %q", operatorBackupName),
					}, nil
				}
				return controller.RestoreExecutionStatus{}, fmt.Errorf("get source PSMDB backup %q: %w", operatorBackupName, err)
			}
			if sourceOpBackup.Status.Destination == "" {
				return controller.RestoreExecutionStatus{
					State:   backupv1.RestoreStatePending,
					Message: fmt.Sprintf("source PerconaServerMongoDBBackup %q has no destination yet", operatorBackupName),
				}, nil
			}
		}

	default:
		return controller.RestoreExecutionStatus{}, fmt.Errorf("unsupported restore source type %q", sourceBackup.Spec.Origin.Type)
	}

	psmdbRestore := &psmdbv1.PerconaServerMongoDBRestore{
		ObjectMeta: metav1.ObjectMeta{
			Name:      restore.Name,
			Namespace: restore.Namespace,
		},
	}

	if err := c.Get(psmdbRestore, restore.Name); err != nil {
		if !apierrors.IsNotFound(err) {
			return controller.RestoreExecutionStatus{}, fmt.Errorf("get PSMDB restore: %w", err)
		}
	} else if exec, retrying, err := recreateRestoreAfterMissedResync(c, restore, psmdbRestore); err != nil || retrying {
		return exec, err
	}

	if _, err := controllerutil.CreateOrUpdate(c.Context(), c.Client(), psmdbRestore, func() error {
		psmdbRestore.Spec.ClusterName = c.Name()
		switch {
		case external:
			// PSMDB reads the dump straight from the storage descriptor built
			// from the Backup's storageRef and external path. spec.storageName is
			// deliberately left empty: when set, the operator resolves the
			// cluster's registered storage, which writes under this Instance's
			// own path, instead of the spec.backupSource descriptor.
			psmdbRestore.Spec.BackupSource = externalSource
			psmdbRestore.Spec.StorageName = ""
			psmdbRestore.Spec.BackupName = ""
		case crossCluster:
			// Copy the source operator backup's storage descriptor verbatim
			// (Destination + S3/Azure/GCS/Minio/Filesystem spec) so PSMDB can
			// read the dump without consulting its own backup list. As for
			// external backups, spec.storageName stays empty: this cluster's
			// storage of the same name writes under another path.
			src := sourceOpBackup.Status
			psmdbRestore.Spec.BackupSource = &psmdbv1.PerconaServerMongoDBBackupStatus{
				Destination: src.Destination,
				StorageName: sourceBackup.Spec.StorageRef.Name,
				S3:          src.S3,
				Azure:       src.Azure,
				GCS:         src.GCS,
				Minio:       src.Minio,
				Filesystem:  src.Filesystem,
				Type:        src.Type,
				PBMname:     src.PBMname,
			}
			psmdbRestore.Spec.StorageName = ""
			psmdbRestore.Spec.BackupName = ""
		default:
			psmdbRestore.Spec.BackupName = operatorBackupName
			psmdbRestore.Spec.BackupSource = nil
		}
		psmdbRestore.Spec.PITR = desiredPITR
		applyRestoreParams(&psmdbRestore.Spec, restoreParams)
		return controllerutil.SetControllerReference(restore, psmdbRestore, c.Client().Scheme())
	}); err != nil {
		return controller.RestoreExecutionStatus{}, fmt.Errorf("create or update PSMDB restore: %w", err)
	}

	out := controller.RestoreExecutionStatus{
		OperatorRestoreRef: &commonv1.TypedObjectRef{
			Group: psmdbv1.SchemeGroupVersion.Group,
			Kind:  "PerconaServerMongoDBRestore",
			Name:  psmdbRestore.Name,
		},
		// The operator's restore status has no start time of its own, so the
		// PerconaServerMongoDBRestore object's own creation is the best
		// available signal for when the operator was told to begin.
		StartedAt: &psmdbRestore.CreationTimestamp,
	}
	switch psmdbRestore.Status.State {
	case psmdbv1.RestoreStateReady:
		out.State = backupv1.RestoreStateSucceeded
		out.CompletedAt = psmdbRestore.Status.CompletedAt
	case psmdbv1.RestoreStateError:
		out.State = backupv1.RestoreStateFailed
		out.Message = psmdbRestore.Status.Error
	case psmdbv1.RestoreStateRequested, psmdbv1.RestoreStateRunning, psmdbv1.RestoreStateWaiting:
		out.State = backupv1.RestoreStateRunning
	default:
		out.State = backupv1.RestoreStatePending
	}
	return out, nil
}

// recreateRestoreAfterMissedResync replaces a PerconaServerMongoDBRestore that
// ended in Error because psmdb-operator missed a PBM storage resync.
//
// WaitForResync only notices a resync by polling its PBM lock. A resync that
// takes the lock and releases it between polls is never seen, so the operator
// waits out its deadline and marks the restore Error even though PBM has
// already loaded the backup metadata. The operator does not retry a restore
// in Error, so the provider deletes it and creates it again on the next
// reconcile. The second attempt validates without another resync.
//
// The replacement happens once, tracked by the UID stored on the Restore.
// retrying is true when this call deleted the restore or is waiting for that
// delete to finish; the caller must not create a replacement until the object
// is gone.
func recreateRestoreAfterMissedResync(
	c *controller.Context,
	restore *backupv1.Restore,
	psmdbRestore *psmdbv1.PerconaServerMongoDBRestore,
) (controller.RestoreExecutionStatus, bool, error) {
	if psmdbRestore.Status.State != psmdbv1.RestoreStateError || !missedBackupMetaResync(psmdbRestore.Status.Error) {
		return controller.RestoreExecutionStatus{}, false, nil
	}
	replaced := ""
	if restore.Annotations != nil {
		replaced = restore.Annotations[psmdbRestoreMetaRetryAnnotation]
	}
	uid := string(psmdbRestore.UID)
	if replaced != "" && replaced != uid {
		return controller.RestoreExecutionStatus{}, false, nil
	}

	if replaced != uid {
		if restore.Annotations == nil {
			restore.Annotations = map[string]string{}
		}
		restore.Annotations[psmdbRestoreMetaRetryAnnotation] = uid
		if err := c.Client().Update(c.Context(), restore); err != nil {
			return controller.RestoreExecutionStatus{}, false, fmt.Errorf("record restore resync retry: %w", err)
		}
	}
	if psmdbRestore.DeletionTimestamp.IsZero() {
		if err := c.Delete(psmdbRestore); err != nil {
			return controller.RestoreExecutionStatus{}, false, fmt.Errorf("delete PSMDB restore for resync retry: %w", err)
		}
	}
	return controller.RestoreExecutionStatus{
		State: backupv1.RestoreStatePending,
		Message: "Recreating the restore after the operator missed a PBM storage resync " +
			"that already loaded the backup metadata",
	}, true, nil
}

// missedBackupMetaResync reports the operator errors produced when a PBM
// resync finishes before WaitForResync observes its lock. The status text is
// the wait deadline; "get backup meta: not found" is the validation error the
// same race surfaces when the operator gives up before reading the metadata
// the resync just wrote.
func missedBackupMetaResync(statusError string) bool {
	return strings.Contains(statusError, "get backup meta: not found") ||
		strings.Contains(statusError, "resync is not started until deadline")
}

// applyRestoreParams copies the user-chosen selective-restore options and
// replset remapping onto the operator restore. Unset fields leave the
// operator's defaults (restore everything, no remapping) in place.
func applyRestoreParams(dst *psmdbv1.PerconaServerMongoDBRestoreSpec, params perconabackupmongodb.PerconaRestoreParameters) {
	if params.Selective != nil {
		dst.Selective = &psmdbv1.SelectiveRestoreOpts{
			WithUsersAndRoles: params.Selective.WithUsersAndRoles,
			Namespaces:        params.Selective.Namespaces,
			NamespaceFrom:     params.Selective.NamespaceFrom,
			NamespaceTo:       params.Selective.NamespaceTo,
		}
	}
	if len(params.ReplsetRemapping) > 0 {
		dst.RSMap = params.ReplsetRemapping
	}
}

// buildExternalBackupSource builds the PSMDB restore BackupSource for an
// external Backup (origin.type External). The data already lives at
// origin.external.path within the referenced BackupStorage's location, so the
// descriptor is rendered from the storage like an Instance's storages are.
func buildExternalBackupSource(
	c *controller.Context,
	sourceBackup *backupv1.Backup,
) (*psmdbv1.PerconaServerMongoDBBackupStatus, controller.RestoreExecutionStatus, error) {
	external := sourceBackup.Spec.Origin.External
	if external == nil || external.Path == "" {
		return nil, controller.RestoreExecutionStatus{
			State:   backupv1.RestoreStateFailed,
			Message: "External source Backup is missing origin.external.path",
		}, nil
	}

	bs, err := c.BackupStorage(sourceBackup.Spec.StorageRef.Name)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, controller.RestoreExecutionStatus{
				State:   backupv1.RestoreStatePending,
				Message: fmt.Sprintf("Waiting for BackupStorage %q", sourceBackup.Spec.StorageRef.Name),
			}, nil
		}

		return nil, controller.RestoreExecutionStatus{}, fmt.Errorf("get BackupStorage: %w", err)
	}

	key, prefix := externalBackupObjectPrefix(bs, external.Path)

	spec, err := psmdbStorage(c, bs, prefix)
	if err != nil {
		var apiErr apierrors.APIStatus
		switch {
		case apierrors.IsNotFound(err):
			return nil, controller.RestoreExecutionStatus{
				State:   backupv1.RestoreStatePending,
				Message: fmt.Sprintf("Waiting for BackupStorage %q: %v", bs.Name, err),
			}, nil
		case errors.As(err, &apiErr):
			return nil, controller.RestoreExecutionStatus{}, fmt.Errorf("render BackupStorage %q: %w", bs.Name, err)
		}
		return nil, controller.RestoreExecutionStatus{
			State:   backupv1.RestoreStateFailed,
			Message: fmt.Sprintf("BackupStorage %q cannot be used: %v", bs.Name, err),
		}, nil
	}

	source := &psmdbv1.PerconaServerMongoDBBackupStatus{
		Destination: "s3://" + bs.Spec.Location.ObjectStore.Bucket + "/" + key,
		StorageName: sourceBackup.Spec.StorageRef.Name,
	}
	if spec.Type == psmdbv1.BackupStorageMinio {
		source.Minio = &spec.Minio
	} else {
		source.S3 = &spec.S3
	}
	return source, controller.RestoreExecutionStatus{}, nil
}

// externalBackupObjectPrefix is the object key of an external backup and the
// directory PBM lists to find it. The last path segment is the backup name,
// not part of the storage prefix.
func externalBackupObjectPrefix(bs *backupv1.BackupStorage, objectPath string) (key, prefix string) {
	key = path.Join(bs.Spec.Location.ObjectStore.Prefix, strings.Trim(objectPath, "/"))
	prefix = key
	if slash := strings.LastIndex(key, "/"); slash >= 0 {
		prefix = key[:slash]
	}
	return key, prefix
}

// resyncExternalBackup registers the external backup's object prefix on the
// cluster and asks the operator to resync PBM before the restore is created.
//
// A restore resets PBM's backup list to the restored snapshot. Operator 1.24.0
// would resync when that list has no such backup, but the not-found error is
// wrapped so errors.Is does not match and the restore fails instead. wait is
// true until that resync has finished; the caller must not create the operator
// restore before then, or the operator fails it first.
func resyncExternalBackup(
	c *controller.Context,
	restore *backupv1.Restore,
	source *psmdbv1.PerconaServerMongoDBBackupStatus,
) (controller.RestoreExecutionStatus, bool, error) {
	spec, ok := backupStorageFromSource(source)
	if !ok {
		return controller.RestoreExecutionStatus{
			State:   backupv1.RestoreStateFailed,
			Message: "External backup source has no S3 or Minio storage",
		}, true, nil
	}
	spec.Main = false

	if restore.Annotations[externalBackupResyncAnnotation] == externalResyncDone {
		return controller.RestoreExecutionStatus{}, false, nil
	}

	psmdb := &psmdbv1.PerconaServerMongoDB{}
	if err := c.Get(psmdb, c.Name()); err != nil {
		if apierrors.IsNotFound(err) {
			return controller.RestoreExecutionStatus{
				State:   backupv1.RestoreStatePending,
				Message: "Waiting for PerconaServerMongoDB cluster to exist",
			}, true, nil
		}
		return controller.RestoreExecutionStatus{}, false, fmt.Errorf("get PSMDB: %w", err)
	}

	waiting := controller.RestoreExecutionStatus{
		State:   backupv1.RestoreStatePending,
		Message: "Waiting for PBM to resync backup metadata",
	}
	requestedAt, pending := externalResyncRequestedAt(restore.Annotations[externalBackupResyncAnnotation])
	if !pending {
		if err := requestExternalBackupResync(c, psmdb, spec); err != nil {
			return controller.RestoreExecutionStatus{}, false, err
		}
		value := externalResyncPendingPrefix + strconv.FormatInt(time.Now().Unix(), 10)
		if err := setExternalResyncAnnotation(c, restore, value); err != nil {
			return controller.RestoreExecutionStatus{}, false, err
		}
		return waiting, true, nil
	}

	switch {
	case psmdb.PBMResyncNeeded():
		return waiting, true, nil
	case psmdb.PBMResyncInProgress() && time.Since(requestedAt) < externalResyncStuck:
		return waiting, true, nil
	case !psmdb.PBMResyncInProgress() && time.Since(requestedAt) < externalResyncSettle:
		return waiting, true, nil
	}
	if psmdb.PBMResyncInProgress() {
		if err := clearClusterAnnotation(c, psmdb, psmdbv1.AnnotationResyncInProgress); err != nil {
			return controller.RestoreExecutionStatus{}, false, err
		}
	}
	if err := setExternalResyncAnnotation(c, restore, externalResyncDone); err != nil {
		return controller.RestoreExecutionStatus{}, false, err
	}
	return controller.RestoreExecutionStatus{}, false, nil
}

// requestExternalBackupResync adds the external prefix as a non-main storage,
// when no registered storage already lists it, and sets percona.com/resync-pbm.
// The operator resyncs every profile only after that annotation is set; adding
// the storage alone does not.
func requestExternalBackupResync(c *controller.Context, psmdb *psmdbv1.PerconaServerMongoDB, spec psmdbv1.BackupStorageSpec) error {
	original := psmdb.DeepCopy()
	if psmdb.Spec.Backup.Storages == nil {
		psmdb.Spec.Backup.Storages = map[string]psmdbv1.BackupStorageSpec{}
	}
	prefix := storagePrefix(spec)
	if !backupPrefixCovered(psmdb.Spec.Backup.Storages, prefix) {
		name := externalBackupStorageName(prefix)
		if _, exists := psmdb.Spec.Backup.Storages[name]; !exists {
			psmdb.Spec.Backup.Storages[name] = spec
		}
	}
	if !psmdb.PBMResyncNeeded() && !psmdb.PBMResyncInProgress() {
		if psmdb.Annotations == nil {
			psmdb.Annotations = map[string]string{}
		}
		psmdb.Annotations[psmdbv1.AnnotationResyncPBM] = "true"
	}
	if err := c.Client().Patch(c.Context(), psmdb, client.MergeFrom(original)); err != nil {
		return fmt.Errorf("request PBM resync: %w", err)
	}
	return nil
}

func clearClusterAnnotation(c *controller.Context, psmdb *psmdbv1.PerconaServerMongoDB, key string) error {
	original := psmdb.DeepCopy()
	delete(psmdb.Annotations, key)
	if err := c.Client().Patch(c.Context(), psmdb, client.MergeFrom(original)); err != nil {
		return fmt.Errorf("clear cluster annotation %s: %w", key, err)
	}
	return nil
}

func setExternalResyncAnnotation(c *controller.Context, restore *backupv1.Restore, value string) error {
	if restore.Annotations == nil {
		restore.Annotations = map[string]string{}
	}
	restore.Annotations[externalBackupResyncAnnotation] = value
	if err := c.Client().Update(c.Context(), restore); err != nil {
		return fmt.Errorf("record external backup resync: %w", err)
	}
	return nil
}

func externalResyncRequestedAt(value string) (time.Time, bool) {
	raw, ok := strings.CutPrefix(value, externalResyncPendingPrefix)
	if !ok {
		return time.Time{}, false
	}
	sec, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	return time.Unix(sec, 0), true
}

// externalBackupStorageName is a stable engine storage name for an object
// prefix that is not already one of the Instance's storages.
func externalBackupStorageName(prefix string) string {
	hash := fnv.New64a()
	_, _ = hash.Write([]byte(prefix))
	return "ext-" + strconv.FormatUint(hash.Sum64(), 16)
}

func backupStorageFromSource(source *psmdbv1.PerconaServerMongoDBBackupStatus) (psmdbv1.BackupStorageSpec, bool) {
	switch {
	case source != nil && source.S3 != nil:
		return psmdbv1.BackupStorageSpec{Type: psmdbv1.BackupStorageS3, S3: *source.S3}, true
	case source != nil && source.Minio != nil:
		return psmdbv1.BackupStorageSpec{Type: psmdbv1.BackupStorageMinio, Minio: *source.Minio}, true
	default:
		return psmdbv1.BackupStorageSpec{}, false
	}
}

func storagePrefix(spec psmdbv1.BackupStorageSpec) string {
	if spec.Type == psmdbv1.BackupStorageMinio {
		return spec.Minio.Prefix
	}
	return spec.S3.Prefix
}

func backupPrefixCovered(storages map[string]psmdbv1.BackupStorageSpec, prefix string) bool {
	for _, spec := range storages {
		if storagePrefix(spec) == prefix {
			return true
		}
	}
	return false
}

// externalRestoreStorages renders a non-main engine storage for every External
// Backup a Restore of this Instance reads, so the next cluster apply keeps the
// prefix a resync has to list.
func externalRestoreStorages(c *controller.Context) (map[string]psmdbv1.BackupStorageSpec, error) {
	list := &backupv1.RestoreList{}
	if err := c.List(list, client.InNamespace(c.Namespace())); err != nil {
		return nil, fmt.Errorf("list restores: %w", err)
	}
	out := map[string]psmdbv1.BackupStorageSpec{}
	for i := range list.Items {
		restore := &list.Items[i]
		if restore.Spec.InstanceRef.Name != c.Name() || !restore.DeletionTimestamp.IsZero() {
			continue
		}
		ref := restore.Spec.DataSource.Backup
		if restore.Spec.DataSource.Type != backupv1.DataSourceTypeBackup || ref == nil || ref.BackupRef.Name == "" {
			continue
		}
		backup := &backupv1.Backup{}
		if err := c.Get(backup, ref.BackupRef.Name); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return nil, fmt.Errorf("get backup %q: %w", ref.BackupRef.Name, err)
		}
		if backup.Spec.Origin.Type != backupv1.BackupOriginTypeExternal || backup.Spec.Origin.External == nil {
			continue
		}
		bs, err := c.BackupStorage(backup.Spec.StorageRef.Name)
		if err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return nil, fmt.Errorf("get BackupStorage %q: %w", backup.Spec.StorageRef.Name, err)
		}
		_, prefix := externalBackupObjectPrefix(bs, backup.Spec.Origin.External.Path)
		spec, err := psmdbStorage(c, bs, prefix)
		if err != nil {
			continue
		}
		spec.Main = false
		out[externalBackupStorageName(prefix)] = spec
	}
	return out, nil
}

// finishedRestoreStatus returns the recorded outcome of a finished Restore that
// has no PerconaServerMongoDBRestore, and nil for any other Restore.
//
// Every Restore is synced again when the provider restarts. One that was refused
// before anything ran would otherwise run once its source becomes usable, and
// roll back data written since.
func finishedRestoreStatus(c *controller.Context, restore *backupv1.Restore) (*controller.RestoreExecutionStatus, error) {
	switch restore.Status.State {
	case backupv1.RestoreStateSucceeded, backupv1.RestoreStateFailed:
	default:
		return nil, nil
	}
	err := c.Get(&psmdbv1.PerconaServerMongoDBRestore{}, restore.Name)
	if err == nil {
		return nil, nil
	}
	if !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("get PerconaServerMongoDBRestore %q: %w", restore.Name, err)
	}
	return &controller.RestoreExecutionStatus{State: restore.Status.State, Message: restore.Status.Message}, nil
}

// resolveRestoreSource translates the Restore's data source into the operator
// inputs: the Backup CR whose operator mirror the restore reads from, and the
// PITR block when rolling the oplog stream forward.
//
// A nil Backup means the source is not usable yet (or at all) and the caller
// should surface the returned status verbatim.
func resolveRestoreSource(
	c *controller.Context,
	restore *backupv1.Restore,
) (*backupv1.Backup, *psmdbv1.PITRestoreSpec, controller.RestoreExecutionStatus, error) {
	switch restore.Spec.DataSource.Type {
	case backupv1.DataSourceTypeBackup:
		backup, exec, err := resolveBackupSource(c, restore)
		return backup, nil, exec, err
	case backupv1.DataSourceTypePointInTime:
		return resolvePointInTimeSource(c, restore)
	default:
		return nil, nil, controller.RestoreExecutionStatus{
			State:   backupv1.RestoreStateFailed,
			Message: fmt.Sprintf("Unsupported dataSource type %q", restore.Spec.DataSource.Type),
		}, nil
	}
}

// resolveBackupSource restores the state captured by a named Backup CR. The
// Backup mirrors an operator backup of the same name.
func resolveBackupSource(
	c *controller.Context,
	restore *backupv1.Restore,
) (*backupv1.Backup, controller.RestoreExecutionStatus, error) {
	ref := restore.Spec.DataSource.Backup
	if ref == nil || ref.BackupRef.Name == "" {
		return nil, controller.RestoreExecutionStatus{
			State:   backupv1.RestoreStateFailed,
			Message: "Restore dataSource.backup.backupRef.name is required",
		}, nil
	}
	backup := &backupv1.Backup{}
	if err := c.Get(backup, ref.BackupRef.Name); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, controller.RestoreExecutionStatus{
				State:   backupv1.RestoreStatePending,
				Message: "Waiting for source Backup",
			}, nil
		}
		return nil, controller.RestoreExecutionStatus{}, fmt.Errorf("get source Backup: %w", err)
	}
	if backup.Status.State == backupv1.BackupStateFailed {
		return nil, controller.RestoreExecutionStatus{
			State:   backupv1.RestoreStateFailed,
			Message: "Source Backup failed; cannot restore",
		}, nil
	}
	return backup, controller.RestoreExecutionStatus{}, nil
}

// resolvePointInTimeSource rolls the oplog stream forward to a recovery target.
//
// The client names the stream (source Instance + storage) and the target, never
// a backup: PBM needs a base backup to restore before replaying the oplog, and
// selecting it is engine knowledge. The base is the newest Succeeded backup on
// the stream that completed at or before the target.
func resolvePointInTimeSource(
	c *controller.Context,
	restore *backupv1.Restore,
) (*backupv1.Backup, *psmdbv1.PITRestoreSpec, controller.RestoreExecutionStatus, error) {
	pitr := restore.Spec.DataSource.PointInTime
	if pitr == nil {
		return nil, nil, controller.RestoreExecutionStatus{
			State:   backupv1.RestoreStateFailed,
			Message: "Restore dataSource.pointInTime is required when type is \"PointInTime\"",
		}, nil
	}
	// A schema rule already enforces this; repeated for paths that bypass
	// admission.
	if pitr.RecoveryTarget == backupv1.RecoveryTargetDate && pitr.Date == nil {
		return nil, nil, controller.RestoreExecutionStatus{
			State:   backupv1.RestoreStateFailed,
			Message: "Restore dataSource.pointInTime.date is required when recoveryTarget is \"Date\"",
		}, nil
	}

	sourceInstance := restore.Spec.InstanceRef.Name
	if pitr.Source.InstanceRef != nil {
		sourceInstance = pitr.Source.InstanceRef.Name
	}

	base, pending := selectPITRBaseBackup(c, restore.Namespace, sourceInstance, pitr.Source.StorageRef.Name, pitr)
	if pending != nil {
		return nil, nil, *pending, nil
	}

	pitrType, ok := psmdbPITRestoreType(pitr.RecoveryTarget)
	if !ok {
		return nil, nil, controller.RestoreExecutionStatus{
			State:   backupv1.RestoreStateFailed,
			Message: fmt.Sprintf("Restore dataSource.pointInTime.recoveryTarget %q is not supported", pitr.RecoveryTarget),
		}, nil
	}
	out := &psmdbv1.PITRestoreSpec{Type: pitrType}
	if pitr.Date != nil {
		// PSMDB parses the timezone-less date as node-local time, so normalise
		// to UTC first.
		out.Date = &psmdbv1.PITRestoreDate{Time: metav1.NewTime(pitr.Date.UTC())}
	}

	return base, out, controller.RestoreExecutionStatus{}, nil
}

// psmdbPITRestoreType maps a recovery target to the PSMDB operator's
// restore type. The two are spelled differently ("Date" and "date"), and
// the operator fails a restore whose type it does not know.
func psmdbPITRestoreType(target backupv1.RecoveryTarget) (psmdbv1.PITRestoreType, bool) {
	switch target {
	case backupv1.RecoveryTargetDate:
		return psmdbv1.PITRestoreTypeDate, true
	case backupv1.RecoveryTargetLatest:
		return psmdbv1.PITRestoreTypeLatest, true
	default:
		return "", false
	}
}

// selectPITRBaseBackup returns the newest Succeeded Backup on the given stream
// that completed at or before the recovery target. The oplog is replayed
// forward from it, so a base completed *after* the target cannot be used.
func selectPITRBaseBackup(
	c *controller.Context,
	namespace, instanceName, storageName string,
	pitr *backupv1.DataSourcePointInTime,
) (*backupv1.Backup, *controller.RestoreExecutionStatus) {
	list := &backupv1.BackupList{}
	if err := c.Client().List(c.Context(), list,
		client.InNamespace(namespace),
		client.MatchingFields{controller.IndexBackupInstanceName: instanceName},
	); err != nil {
		return nil, &controller.RestoreExecutionStatus{
			State:   backupv1.RestoreStatePending,
			Message: fmt.Sprintf("Listing backups for instance %q: %v", instanceName, err),
		}
	}

	var best *backupv1.Backup
	for i := range list.Items {
		b := &list.Items[i]
		if b.Spec.StorageRef.Name != storageName ||
			b.Status.State != backupv1.BackupStateSucceeded ||
			b.Status.CompletedAt == nil {
			continue
		}
		if pitr.Date != nil && b.Status.CompletedAt.After(pitr.Date.Time) {
			continue
		}
		if best == nil || b.Status.CompletedAt.After(best.Status.CompletedAt.Time) {
			best = b
		}
	}

	if best == nil {
		msg := fmt.Sprintf("No Succeeded backup of instance %q on storage %q to recover from", instanceName, storageName)
		if pitr.Date != nil {
			msg = fmt.Sprintf("%s at or before %s", msg, pitr.Date.UTC().Format(time.RFC3339))
		}
		// Terminal: a later backup completes after the target and cannot be a
		// base, and waiting cannot create a backup that already finished before
		// it. Pending here never ends (for example a target in the gap between
		// an adopted cluster's v1 backups and v2's first full backup).
		return nil, &controller.RestoreExecutionStatus{
			State:   backupv1.RestoreStateFailed,
			Message: msg,
		}
	}

	return best, nil
}

// CleanupBackup removes the operator PerconaServerMongoDBBackup, honoring the
// Backup's DeletionPolicy:
//
//   - Delete (default): leave the percona.com/delete-backup finalizer in
//     place and issue a Delete on the PerconaServerMongoDBBackup. The PSMDB
//     operator will run PBM's delete-backup against the storage to purge
//     the underlying object, then release its own finalizer.
//   - Retain: strip the percona.com/delete-backup finalizer first so PSMDB
//     does NOT touch the storage, then delete the CR. The S3 object is
//     left in place for out-of-band recovery or manual cleanup.
//
// In both cases CleanupBackup returns done=true only once the
// PerconaServerMongoDBBackup has fully gone away.
func (p *PSMDBProvider) CleanupBackup(c *controller.Context, backup *backupv1.Backup) (bool, error) {
	psmdbBackup := &psmdbv1.PerconaServerMongoDBBackup{}
	err := c.Get(psmdbBackup, backup.Name)
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("get PSMDB backup for cleanup: %w", err)
	}

	if backup.Spec.DeletionPolicy == backupv1.BackupDeletionPolicyRetain {
		// Strip the storage-protection finalizer BEFORE deletion so the
		// PSMDB operator skips its delete-backup hook and the underlying
		// S3 object is preserved.
		if controllerutil.RemoveFinalizer(psmdbBackup, psmdbDeleteBackupFinalizer) {
			if err := c.Client().Update(c.Context(), psmdbBackup); err != nil {
				return false, fmt.Errorf("remove finalizer from PSMDB backup: %w", err)
			}
		}
	}

	if psmdbBackup.DeletionTimestamp.IsZero() {
		if err := c.Delete(psmdbBackup); err != nil {
			return false, fmt.Errorf("delete PSMDB backup: %w", err)
		}
	}
	// For the Delete path, requeue until PSMDB has run its delete-backup
	// finalizer and the CR is gone. For the Retain path, the CR will
	// disappear as soon as our finalizer-strip update commits.
	return false, nil
}

// CleanupRestore deletes the PerconaServerMongoDBRestore. The restore CR is
// run-to-completion and carries no protective finalizer, so a single delete
// is sufficient.
func (p *PSMDBProvider) CleanupRestore(c *controller.Context, restore *backupv1.Restore) (bool, error) {
	psmdbRestore := &psmdbv1.PerconaServerMongoDBRestore{}
	err := c.Get(psmdbRestore, restore.Name)
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("get PSMDB restore for cleanup: %w", err)
	}
	if psmdbRestore.DeletionTimestamp.IsZero() {
		if err := c.Delete(psmdbRestore); err != nil {
			return false, fmt.Errorf("delete PSMDB restore: %w", err)
		}
	}
	return false, nil
}

// enqueueRestoreInstance maps a Restore event to a reconcile request for the
// Instance it targets, so the Instance's status tracks the restore's lifecycle.
func enqueueRestoreInstance() func(ctx context.Context, obj client.Object) []reconcile.Request {
	return func(_ context.Context, obj client.Object) []reconcile.Request {
		r, ok := obj.(*backupv1.Restore)
		if !ok || r.Spec.InstanceRef.Name == "" {
			return nil
		}
		return []reconcile.Request{{
			NamespacedName: types.NamespacedName{
				Namespace: r.Namespace,
				Name:      r.Spec.InstanceRef.Name,
			},
		}}
	}
}
