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
	"strings"

	goversion "github.com/hashicorp/go-version"
	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	backupv1 "github.com/openeverest/openeverest/api/v2/backup/v1"
	oecorev1 "github.com/openeverest/openeverest/api/v2/core/v1"
	monitoringv1 "github.com/openeverest/openeverest/api/v2/monitoring/v1"
	"github.com/openeverest/openeverest/provider-runtime/v2/controller"

	"github.com/openeverest/provider-percona-server-mongodb/definition/backupclasses"
	"github.com/openeverest/provider-percona-server-mongodb/internal/common"
)

const (
	psmdbDefaultConfigurationTemplate = `
      operationProfiling:
        mode: slowOp
`
	defaultBackupStartingTimeout = 120
)

var maxUnavailable = intstr.FromInt(1)

// defaultSpec returns the default PerconaServerMongoDBSpec for new instances.
func defaultSpec() psmdbv1.PerconaServerMongoDBSpec {
	return psmdbv1.PerconaServerMongoDBSpec{
		UpdateStrategy: psmdbv1.SmartUpdateStatefulSetStrategyType,
		UpgradeOptions: psmdbv1.UpgradeOptions{
			Apply:    "disabled",
			Schedule: "0 4 * * *",
			SetFCV:   true,
		},
		PMM: psmdbv1.PMMSpec{},
		Replsets: []*psmdbv1.ReplsetSpec{
			{
				Name:          "rs0",
				Configuration: psmdbv1.MongoConfiguration(psmdbDefaultConfigurationTemplate),
				MultiAZ: psmdbv1.MultiAZ{
					PodDisruptionBudget: &psmdbv1.PodDisruptionBudgetSpec{
						MaxUnavailable: &maxUnavailable,
					},
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{},
					},
				},
				Size: 3,
				VolumeSpec: &psmdbv1.VolumeSpec{
					PersistentVolumeClaim: psmdbv1.PVCSpec{
						PersistentVolumeClaimSpec: &corev1.PersistentVolumeClaimSpec{
							Resources: corev1.VolumeResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceStorage: legacyStorageSize.DeepCopy(),
								},
							},
						},
					},
				},
			},
		},
		Sharding: psmdbv1.Sharding{
			Enabled: false,
		},
		StorageScaling: &psmdbv1.StorageScalingSpec{
			EnableVolumeScaling: true,
		},
	}
}

// convergedCRVersion decides the CRVersion to apply. New clusters leave it
// unset: the operator's setCRVersion persists its own version into the CR on
// the first reconcile, so no restart is implied and the value never floats.
// An existing cluster lagging behind the running operator needs a rolling
// restart to converge, so the bump is gated on maintenance approval and the
// CR keeps its current version until the owner authorizes. A CR at or ahead
// of the running operator (e.g. after a provider chart rollback) is left
// alone: converging is only ever an upgrade.
func convergedCRVersion(c *controller.Context) (string, error) {
	current := &psmdbv1.PerconaServerMongoDB{}
	if err := c.Get(current, c.Name()); err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", fmt.Errorf("fetching current PSMDB CR: %w", err)
	}
	if current.Spec.CRVersion == "" {
		// Mid-creation: the operator has not pinned it yet.
		return "", nil
	}

	operatorVer, err := operatorVersion(c)
	if err != nil {
		// The version only gates this one field: hold the safe current value
		// and keep the rest of spec management going rather than failing Sync.
		log.FromContext(c.Context()).Error(err, "Operator version discovery failed; holding current CRVersion", "crVersion", current.Spec.CRVersion)
		return current.Spec.CRVersion, nil
	}
	if !versionLessThan(current.Spec.CRVersion, operatorVer) {
		return current.Spec.CRVersion, nil
	}

	token := "upgrade-to-" + operatorVer
	spec, err := c.ProviderSpec()
	if err != nil {
		// The token must stay stable while the action is pending; a transient
		// Provider read failure must not flap it to the fallback.
		return "", fmt.Errorf("fetching provider spec for the approval token: %w", err)
	}
	if spec.Release != nil && spec.Release.Version != "" {
		token = "upgrade-to-" + spec.Release.Version
	}
	approved := c.RequestMaintenance(token,
		"Apply the new engine compatibility version (causes a brief rolling restart)",
		clusterRestartSeverity(current))
	if approved {
		return operatorVer, nil
	}
	return current.Spec.CRVersion, nil
}

// versionLessThan reports a < b semantically, falling back to inequality-means-
// not-less when either side does not parse (a definition bug must hold, not
// churn).
func versionLessThan(a, b string) bool {
	va, errA := goversion.NewVersion(a)
	vb, errB := goversion.NewVersion(b)
	if errA != nil || errB != nil {
		return false
	}
	return va.LessThan(vb)
}

// SyncPSMDB creates or updates the PerconaServerMongoDB resource based on the Instance spec.
func SyncPSMDB(c *controller.Context) error {
	l := log.FromContext(c.Context())
	l.Info("Syncing PSMDB cluster", "cluster", c.Name())

	defer l.Info("PSMDB cluster synced", "cluster", c.Name())

	meta := c.ObjectMeta(c.Name())
	meta.Finalizers = []string{naming.FinalizerDeletePSMDBPodsInOrder}
	if deletesVolumes(c) {
		meta.Finalizers = append(meta.Finalizers, naming.FinalizerDeletePVC)
	}
	psmdb := &psmdbv1.PerconaServerMongoDB{
		ObjectMeta: meta,
		Spec:       defaultSpec(),
	}

	// Converge CRVersion onto the bundled operator only with the owner's
	// approval: the bump rolls the database one node at a time.
	crVersion, err := convergedCRVersion(c)
	if err != nil {
		return err
	}
	psmdb.Spec.CRVersion = crVersion

	// Get the engine component spec
	engine := c.Instance().Spec.Components[common.ComponentEngine]
	// No need to check if engine is nil, it is guaranteed to be present by the validator
	psmdb.Spec.Unsafe = unsafeFlags(c)
	storageScaling, err := instanceStorageScalingSpec(c.Instance())
	if err != nil {
		return err
	}
	psmdb.Spec.StorageScaling = storageScaling
	vpa, err := instanceVPASpec(c.Instance())
	if err != nil {
		return err
	}
	psmdb.Spec.VPA = vpa

	// Set the image: use the user-specified image if provided, otherwise resolve
	// from the version bundle (engine.Version is populated by the provider-runtime)
	// or fall back to the provider's default image.
	if engine.Image != "" {
		// User explicitly specified an image override.
		psmdb.Spec.Image = engine.Image
	} else {
		spec, err := c.ProviderSpec()
		if err != nil {
			return err
		}
		if engine.Version != "" {
			psmdb.Spec.Image = controller.GetImageForVersion(spec, common.ComponentEngine, engine.Version)
		}
		if psmdb.Spec.Image == "" {
			psmdb.Spec.Image = controller.GetDefaultImageForComponent(spec, common.ComponentEngine)
		}
	}
	psmdb.Spec.ImagePullPolicy = corev1.PullIfNotPresent

	replsets, err := configureReplsets(c)
	if err != nil {
		return err
	}
	psmdb.Spec.Replsets = replsets
	if isSharded(c) {
		psmdb.Spec.Sharding.Enabled = true
		configsvr, err := configureConfigServerReplset(c)
		if err != nil {
			return err
		}
		psmdb.Spec.Sharding.ConfigsvrReplSet = configsvr
		mongos, err := configureMongos(c)
		if err != nil {
			return err
		}
		psmdb.Spec.Sharding.Mongos = mongos
	}
	live, err := liveEngine(c)
	if err != nil {
		return err
	}
	holds, err := holdStorage(c, live)
	if err != nil {
		return fmt.Errorf("compare storage with the volumes: %w", err)
	}
	applyStorageHolds(psmdb, holds)
	for _, hold := range holds {
		if hold.reason == reasonStorageSizeRequired {
			// LEGACY (spec 015, E6): the Context offers no Event recorder,
			// so the size to write is logged. Status publishes it too, as
			// status.components[].storage.size.
			log.FromContext(c.Context()).Info(hold.message, "component", hold.component, "size", hold.held.String())
		}
	}
	applyScheduling(c, psmdb)
	labelPods(c, psmdb)
	if err := renderMonitoringPodAnnotations(c, psmdb); err != nil {
		return fmt.Errorf("render monitoring pod annotations: %w", err)
	}

	backupSpec, err := buildBackupSpec(c)
	if err != nil {
		return err
	}
	psmdb.Spec.Backup = backupSpec
	preferHiddenForBackups(psmdb)

	usersSecretName := credentialsSecret(c.Name())
	if err := moveUsersSecret(c, usersSecretName); err != nil {
		return err
	}

	tls, err := tlsParameters(c)
	if err != nil {
		return err
	}
	keep, err := keepCertificates(c, tls)
	if err != nil {
		return err
	}
	configureTLS(psmdb, tls, keep)
	if err := holdCRVersionForPBMSecret(c, psmdb, keep); err != nil {
		return err
	}
	psmdb.Spec.Unsafe.TLS = !tlsEnabled(tls.Mode)
	if err := acceptClientsWithoutCertificates(c, psmdb, tls); err != nil {
		return fmt.Errorf("configure TLS: %w", err)
	}

	if err := configureMetricsExporter(c, psmdb, usersSecretName); err != nil {
		return fmt.Errorf("configure metrics exporter: %w", err)
	}
	mirrorReplsetOntoHidden(psmdb)
	if err := syncMonitorCredential(c, usersSecretName); err != nil {
		return fmt.Errorf("sync monitor credential: %w", err)
	}

	// Ensuring user secret MUST run before applyPMMBindings: when PMM
	// is enabled, it creates or updates the user secret to hold
	// PMM_SERVER_TOKEN, which would make ensureUserSecret and
	// ensureDataSourceCredentials treat the secret as already provisioned and
	// skip copying the secret.
	if ref := c.Instance().Spec.UserSecretRef; ref != nil {
		// When the user seeds initial credentials via spec.userSecretRef, copy
		// them into the users secret because the secret name is assumed by
		// connection details.
		// The source secret is provided by the user; it is kept untouched and
		// survives Instance deletion. This may be revised if we decide to
		// restrict one Instance owns one user-supplied secret.
		if err := ensureUserSecret(c, ref.Name, usersSecretName); err != nil {
			return err
		}
	} else if c.Instance().Spec.DataSource != nil {
		// When seeding from a DataSource, the target cluster's users secret must
		// contain the same credentials as the source cluster. The PSMDB backup
		// embeds credential hashes; mismatched secrets render the restored data
		// inaccessible.
		if err := ensureDataSourceCredentials(c, usersSecretName); err != nil {
			return err
		}
	}

	// Configure PMM after ensuring data source user credentials: it adds
	// PMM_SERVER_TOKEN to the users secret or creates the users secret if
	// none exists.
	if err := applyPMMBindings(c, psmdb, usersSecretName); err != nil {
		return err
	}

	psmdb.Spec.Secrets = &psmdbv1.SecretsSpec{
		Users:         usersSecretName,
		EncryptionKey: c.Name() + "-mongodb-encryption-key",
		// Left empty, the operator names the secret it generates itself.
		SSL:         tls.CertificateSecretName,
		SSLInternal: internalCertificateSecretName(c, tls),
	}

	oplogSpanMin := detachOplogSpanMin(psmdb)
	if err := applyPSMDB(c, psmdb); err != nil {
		return err
	}
	if err := syncReclaimPolicy(c); err != nil {
		return err
	}
	if err := syncOplogSpanMin(c, oplogSpanMin); err != nil {
		return err
	}

	if err := deleteUnusedHiddenVolumes(c); err != nil {
		return err
	}
	hiddenPending := hiddenStartPending(c, psmdb)

	// Initial seeding from .spec.dataSource: gated on the engine being Ready
	// AND PSMDB having published a BackupVersion. Issuing the Restore before
	// the operator has selected a backup-agent image causes the restore to
	// hang in a Waiting state. While the gate is not satisfied the helper is
	// not invoked and StatusPSMDB reports the Restoring operation so callers
	// know the Instance is still being seeded.
	if c.Instance().Spec.DataSource != nil {
		current := &psmdbv1.PerconaServerMongoDB{}
		if err := c.Get(current, c.Name()); err != nil {
			// Cluster has not been created yet (first Sync). The next
			// reconcile after the PSMDB CR appears will re-enter this branch.
			return nil
		}

		if authErr := unrecoverableAuthError(current); authErr != "" && !dataSourceSeeded(c) {
			// The users secret does not match the credentials the engine
			// expects (e.g. a wrong userSecretRef or credentials that differ
			// from the backup's origin). The operator retries, but it's
			// a terminal failure: as instance sets immutable userSecretRef.
			c.SetDataSourceStatus(controller.DataSourceStatus{
				Done:    true,
				State:   controller.DataSourceStateFailed,
				Reason:  oecorev1.ReasonDataSourceUserSecretMismatch,
				Message: "restore failed: supplied credentials do not match the users in the source backup: " + authErr,
			})
			return nil
		}
		if current.Status.State != psmdbv1.AppStateReady || current.Status.BackupVersion == "" {
			c.SetDataSourceStatus(controller.DataSourceStatus{
				Done:    false,
				State:   controller.DataSourceStateWaiting,
				Reason:  oecorev1.ReasonDataSourceWaitingForCluster,
				Message: "waiting for PerconaServerMongoDB to be Ready and publish a BackupVersion",
			})
			return nil
		}
		if _, err := c.ReconcileDataSource(); err != nil {
			return fmt.Errorf("reconcile data source: %w", err)
		}
	}

	if hiddenPending {
		return controller.WaitFor("hidden members start once the volumes of earlier ones are deleted")
	}
	return nil
}

// dataSourceSeeded reports whether the Instance was already seeded from
// .spec.dataSource. An auth error seen after that says nothing about the
// credentials it was seeded with.
func dataSourceSeeded(c *controller.Context) bool {
	return meta.IsStatusConditionTrue(c.Instance().Status.Conditions, oecorev1.ConditionDataSourceReady)
}

// unrecoverableAuthError returns the operator's error message when
// the users secret credentials are rejected by mongod (retrying cannot
// fix that). The operator's state flaps between error and
// initializing while it retries, so every True condition is checked.
// It also checks status.Message for authentication error to capture
// cases when error condition is already set with other unrelated errors.
// Other errors are ignored; they may be transient.
//
// A ready cluster accepted its credentials. The operator never clears an error
// condition, and a restore can leave one behind: it replaces the users
// collection, so a login made at that moment is rejected.
func unrecoverableAuthError(psmdb *psmdbv1.PerconaServerMongoDB) string {
	if psmdb.Status.State == psmdbv1.AppStateReady {
		return ""
	}
	if psmdb.Status.State == psmdbv1.AppStateError &&
		strings.Contains(psmdb.Status.Message, "AuthenticationFailed") {
		return psmdb.Status.Message
	}

	for _, cond := range psmdb.Status.Conditions {
		if cond.Status == psmdbv1.ConditionTrue &&
			cond.Type == psmdbv1.AppStateError &&
			strings.Contains(cond.Message, "AuthenticationFailed") {
			return cond.Message
		}
	}

	return ""
}

// allow unsafe for replset and mongos when the configured replicas fall below the
// production-safe minimum; the rest are kept at their safe defaults
// (Presets are expected to relax them when needed).
func unsafeFlags(c *controller.Context) psmdbv1.UnsafeFlags {
	const (
		productionSafeReplsetSize = 3
		productionSafeMongosSize  = 3
		allowUnsafeTLS            = false
		allowUnsafeTermination    = false
		allowUnsafeBackup         = false
	)

	components := c.Instance().Spec.Components
	engineReplicas := components[common.ComponentEngine].Replicas
	proxyReplicas := components[common.ComponentProxy].Replicas

	return psmdbv1.UnsafeFlags{
		TLS:                    allowUnsafeTLS,
		ReplsetSize:            engineReplicas != nil && *engineReplicas < productionSafeReplsetSize,
		MongosSize:             proxyReplicas != nil && *proxyReplicas < productionSafeMongosSize,
		TerminationGracePeriod: allowUnsafeTermination,
		BackupIfUnhealthy:      allowUnsafeBackup,
	}
}

// appliedUsersSecret returns the Secret with the credentials MongoDB accepts.
// The operator updates its internal copy of the users Secret only once it has
// applied a change to MongoDB, so until then the copy has the password that
// still works. Before the operator has made the copy, the users Secret is what
// it creates the users from.
func appliedUsersSecret(c *controller.Context, psmdb *psmdbv1.PerconaServerMongoDB) (*corev1.Secret, error) {
	secret := &corev1.Secret{}
	name := psmdbv1.InternalUserSecretName(psmdb)
	err := c.Get(secret, name)
	if apierrors.IsNotFound(err) {
		// The Secret the cluster reads, which Sync names; credentialsSecret
		// until the cluster has its spec.
		name = credentialsSecret(c.Name())
		if psmdb.Spec.Secrets != nil && psmdb.Spec.Secrets.Users != "" {
			name = psmdb.Spec.Secrets.Users
		}
		err = c.Get(secret, name)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get credentials secret %s: %w", name, err)
	}
	return secret, nil
}

// enqueueAppliedUsersSecretInstance maps the operator's internal copy of a
// cluster's users Secret to the Instance of that cluster.
func enqueueAppliedUsersSecretInstance() func(ctx context.Context, obj client.Object) []reconcile.Request {
	return func(_ context.Context, obj client.Object) []reconcile.Request {
		// The name psmdbv1.InternalUserSecretName builds.
		instance, isInternal := strings.CutPrefix(obj.GetName(), "internal-")
		instance, isUsers := strings.CutSuffix(instance, "-users")
		if !isInternal || !isUsers || instance == "" {
			return nil
		}
		return []reconcile.Request{{
			NamespacedName: types.NamespacedName{Namespace: obj.GetNamespace(), Name: instance},
		}}
	}
}

// buildConnectionDetails combines the credentials MongoDB accepts with host info
// to produce a set of well-known connection details.
func buildConnectionDetails(c *controller.Context, psmdb *psmdbv1.PerconaServerMongoDB) (controller.ConnectionDetails, error) {
	secret, err := appliedUsersSecret(c, psmdb)
	if err != nil {
		return controller.ConnectionDetails{}, err
	}

	host, err := withoutHiddenHosts(c, psmdb, psmdb.Status.Host)
	if err != nil {
		return controller.ConnectionDetails{}, err
	}
	port := "27017"

	username := string(secret.Data[psmdbv1.EnvMongoDBDatabaseAdminUser])
	password := string(secret.Data[psmdbv1.EnvMongoDBDatabaseAdminPassword])

	ca, tlsRequired, err := tlsConnection(c)
	if err != nil {
		return controller.ConnectionDetails{}, err
	}

	details := controller.ConnectionDetails{
		Type:     "mongodb",
		Provider: "percona-server-mongodb",
		Host:     host,
		Port:     port,
		Username: username,
		Password: password,
		URI:      fmt.Sprintf("mongodb://%s:%s@%s/admin?tls=%t", username, password, host, tlsRequired),
	}
	if len(ca) > 0 {
		// Clients verify the instance's certificate against this CA
		// (tlsCAFile); the operator's own CA is not publicly trusted.
		details.AdditionalProperties = map[string]string{caKey: string(ca)}
	}

	return details, nil
}

// ensureUserSecret copies the user-supplied credentials secret
// referenced by .spec.userSecretRef into the canonical users secret so the
// engine bootstraps with those credentials. It is idempotent: once the
// canonical secret exists it is not overwritten.
func ensureUserSecret(c *controller.Context, sourceSecretName, targetSecretName string) error {
	// If the target secret already exists, a previous reconcile created it (or
	// the engine has since rotated it); leave it untouched.
	targetSecret := &corev1.Secret{}
	err := c.Get(targetSecret, targetSecretName)
	if err == nil {
		return nil
	}

	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("get target user secret %q: %w", targetSecretName, err)
	}

	sourceSecret := &corev1.Secret{}
	if err := c.Get(sourceSecret, sourceSecretName); err != nil {
		return fmt.Errorf("get source credentials secret %q: %w", sourceSecretName, err)
	}

	return createSecret(c, targetSecretName, sourceSecret.Data)
}

// ensureDataSourceCredentials copies the users secret from the source Instance
// to the target Instance when seeding from .spec.dataSource.
// This is idempotent: if the target secret already exists it is not
// overwritten, ensuring reconcile loops don't corrupt credentials.
func ensureDataSourceCredentials(c *controller.Context, targetSecretName string) error {
	// If the target secret already exists, we're done. Either a previous
	// reconcile created it or the user pre-provisioned it manually.
	targetSecret := &corev1.Secret{}
	if err := c.Get(targetSecret, targetSecretName); err == nil {
		return nil
	}

	sourceInstanceName, err := dataSourceInstanceName(c)
	if err != nil {
		return err
	}
	if sourceInstanceName == "" {
		// The source cannot be resolved yet (or at all); ReconcileDataSource
		// surfaces that as a condition. Let Sync continue — the gate on
		// PSMDB Ready + BackupVersion holds the restore.
		return nil
	}

	// The users Secret the source Instance's cluster reads.
	sourceSecretName, err := usersSecretOf(c, sourceInstanceName)
	if err != nil {
		return err
	}
	sourceSecret := &corev1.Secret{}
	if err := c.Get(sourceSecret, sourceSecretName); err != nil {
		if apierrors.IsNotFound(err) {
			c.SetDataSourceStatus(controller.DataSourceStatus{
				Done:    true,
				State:   controller.DataSourceStateFailed,
				Reason:  oecorev1.ReasonDataSourceFailed,
				Message: fmt.Sprintf("source Instance credentials secret %q not found; the source Instance may have been deleted", sourceSecretName),
			})
			return &controller.DataSourceConfigError{
				Reason:  oecorev1.ReasonDataSourceFailed,
				Message: fmt.Sprintf("source Instance credentials secret %q not found; the source Instance may have been deleted", sourceSecretName),
			}
		}
		return fmt.Errorf("get source credentials secret %q: %w", sourceSecretName, err)
	}

	// Create the target secret with the same data.
	return createSecret(c, targetSecretName, sourceSecret.Data)
}

// createSecret creates the secret named targetSecretName populated with data.
func createSecret(c *controller.Context, targetSecretName string, data map[string][]byte) error {
	newSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      targetSecretName,
			Namespace: c.Namespace(),
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "everest",
				"app.kubernetes.io/instance":   c.Name(),
			},
		},
		Data: data,
	}
	if err := c.Client().Create(c.Context(), newSecret); err != nil {
		if apierrors.IsAlreadyExists(err) {
			// Race: another reconcile beat us to it.
			return nil
		}
		return fmt.Errorf("create target secret %q: %w", targetSecretName, err)
	}
	return nil
}

// dataSourceInstanceName resolves the Instance whose data is being seeded from.
// A "Backup" source names it indirectly, through the referenced Backup CR's
// .spec.instanceRef; a "PointInTime" source names it directly (required by a
// CEL rule on Instance, since a new Instance has no stream of its own to
// default to). An empty name means the source is not resolvable yet.
func dataSourceInstanceName(c *controller.Context) (string, error) {
	ds := c.Instance().Spec.DataSource
	switch ds.Type {
	case backupv1.DataSourceTypeBackup:
		if ds.Backup == nil || ds.Backup.BackupRef.Name == "" {
			return "", nil
		}
		srcBackup := &backupv1.Backup{}
		if err := c.Get(srcBackup, ds.Backup.BackupRef.Name); err != nil {
			if apierrors.IsNotFound(err) {
				return "", nil
			}
			return "", fmt.Errorf("get source Backup %q for credential copy: %w", ds.Backup.BackupRef.Name, err)
		}
		if srcBackup.Spec.Origin.InstanceRef == nil {
			return "", fmt.Errorf(
				"no source instance exists for backup %q created from import",
				ds.Backup.BackupRef.Name,
			)
		}
		return srcBackup.Spec.Origin.InstanceRef.Name, nil
	case backupv1.DataSourceTypePointInTime:
		if ds.PointInTime == nil || ds.PointInTime.Source.InstanceRef == nil {
			return "", nil
		}
		return ds.PointInTime.Source.InstanceRef.Name, nil
	default:
		return "", nil
	}
}

// CleanupPSMDB handles deletion of the PSMDB cluster.
func CleanupPSMDB(c *controller.Context) error {
	l := log.FromContext(c.Context())
	l.Info("Cleaning up PSMDB cluster", "cluster", c.Name())

	// The policy may have changed since the last Sync.
	if err := syncReclaimPolicy(c); err != nil {
		return err
	}

	psmdb := &psmdbv1.PerconaServerMongoDB{
		ObjectMeta: c.ObjectMeta(c.Name()),
	}
	if err := c.Delete(psmdb); err != nil {
		return err
	}

	l.Info("PSMDB cluster cleaned up", "cluster", c.Name())

	return nil
}

// PSMDBProvider implements the ProviderInterface.
type PSMDBProvider struct {
	controller.BaseProvider
	client client.Client
}

// SetClient injects the Kubernetes client into the provider.
// Must be called after reconciler.New() and before r.Start().
// TODO: this is not great, change the way manager is configured
// so injection is not necessary.
func (p *PSMDBProvider) SetClient(c client.Client) {
	p.client = c
}

// NewPSMDBProviderInterface creates a new PSMDB provider.
// The provider name must match the Provider CR name so the runtime
// can automatically fetch schemas and version metadata from it.
// Call SetClient on the returned provider before starting the reconciler
// so backup imports can read the BackupStorage credentials.
func NewPSMDBProviderInterface() *PSMDBProvider {
	p := &PSMDBProvider{}

	p.BaseProvider = controller.BaseProvider{
		ProviderName: "percona-server-mongodb",
		SchemeFuncs: []func(*runtime.Scheme) error{
			psmdbv1.SchemeBuilder.AddToScheme,
			// Sync lists MonitoringBindings and the conformance harness's scheme has only these.
			monitoringv1.SchemeBuilder.AddToScheme,
			// Deployments are read to discover the running operator version,
			// StatefulSets to tell whether the cluster has rolled out.
			appsv1.AddToScheme,
			// StorageClasses tell whether volumes can be expanded.
			storagev1.AddToScheme,
		},
		WatchConfigs: []controller.WatchConfig{
			// Watch owned PSMDB resources - only trigger on spec changes
			// TODO: do we need some predicate? The
			// GenerationChangedPredicate definitely isn't correct because
			// we need to be notified when the status changes so we can
			// update the Instance status.
			controller.WatchOwned(&psmdbv1.PerconaServerMongoDB{}),
			// Watch Restores so the Instance stops reporting a restore as soon
			// as one reaches a terminal state. The engine usually reports ready
			// before the Restore CR does, so without this the Instance would
			// keep reporting it until an unrelated event arrived. Standalone
			// Restores are not owned by the Instance, so map them via
			// spec.instanceRef.
			controller.WatchExternal(&backupv1.Restore{},
				handler.EnqueueRequestsFromMapFunc(enqueueRestoreInstance()),
			),
			// Watch the cluster's StatefulSets: the Instance has converged
			// only once they have rolled out, which the operator's own status
			// can report too early. They are owned by the
			// PerconaServerMongoDB, so map them by their cluster label.
			controller.WatchExternal(&appsv1.StatefulSet{},
				handler.EnqueueRequestsFromMapFunc(enqueueStatefulSetInstance()),
			),
			// Watch the operator's internal copy of the users Secret, so the
			// connection details follow a password change. The operator updates
			// it once MongoDB accepts the new password. It is not owned by the
			// Instance, so map it by name.
			controller.WatchExternal(&corev1.Secret{},
				handler.EnqueueRequestsFromMapFunc(enqueueAppliedUsersSecretInstance()),
			),
			// Watch operator backups so latestRestorableTime refreshes
			// (stamped by PBM on ready backups) propagate to
			// instance.status.backup.storages via BackupStorageStatuses.
			// Operator backups are not owned by the Instance, so map them
			// to the parent via spec.clusterName.
			controller.WatchExternal(&psmdbv1.PerconaServerMongoDBBackup{},
				handler.EnqueueRequestsFromMapFunc(enqueueOperatorBackupInstance()),
			),
			// Watch v2 Backups so the recovery window, which starts at this
			// Instance's first Succeeded Backup, updates when that status is
			// written. Operator-backup events can arrive before the Backup
			// status does.
			controller.WatchExternal(&backupv1.Backup{},
				handler.EnqueueRequestsFromMapFunc(enqueueBackupInstance()),
			),
		},
	}
	p.SetShippedBackupClasses(backupclasses.Shipped())

	return p
}

// Sync ensures all resources exist and are configured correctly.
func (p *PSMDBProvider) Sync(c *controller.Context) error {
	return SyncPSMDB(c)
}

// Status reports what the provider observes about the cluster.
func (p *PSMDBProvider) Status(c *controller.Context) (controller.Status, error) {
	return StatusPSMDB(c)
}

// Cleanup handles deletion of the cluster and any necessary cleanup.
func (p *PSMDBProvider) Cleanup(c *controller.Context) error {
	return CleanupPSMDB(c)
}

// BackupWatches implements controller.BackupWatcher. The runtime's Backup
// reconciler watches PerconaServerMongoDBBackup CRs as owned resources so
// operator status changes are routed directly to the parent Backup CR via
// owner-reference based enqueue (1:1, no Instance fan-out). SyncBackup sets
// the controller reference from Backup -> PerconaServerMongoDBBackup, so
// owner-based enqueue applies to every adopted backup. Operator-emitted
// scheduled backups are still routed through the Instance reconciler (where
// they get mirrored into Backup CRs) until the next SyncBackup adopts them.
func (p *PSMDBProvider) BackupWatches() []controller.WatchConfig {
	return []controller.WatchConfig{
		controller.WatchOwned(&psmdbv1.PerconaServerMongoDBBackup{}),
	}
}

// RestoreWatches mirrors BackupWatches for PerconaServerMongoDBRestore.
func (p *PSMDBProvider) RestoreWatches() []controller.WatchConfig {
	return []controller.WatchConfig{
		controller.WatchOwned(&psmdbv1.PerconaServerMongoDBRestore{}),
	}
}

// Compile-time interface checks
var _ controller.ProviderInterface = (*PSMDBProvider)(nil)
var _ controller.ReferenceValidator = (*PSMDBProvider)(nil)
var _ controller.WatchProvider = (*PSMDBProvider)(nil)
var _ controller.BackupProvider = (*PSMDBProvider)(nil)
var _ controller.BackupWatcher = (*PSMDBProvider)(nil)
var _ controller.RestoreWatcher = (*PSMDBProvider)(nil)
var _ controller.BackupMirror = (*PSMDBProvider)(nil)
var _ controller.BackupImporter = (*PSMDBProvider)(nil)
var _ controller.InstanceBackupStatusReporter = (*PSMDBProvider)(nil)
