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
	"regexp"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation/field"

	backupv1alpha1 "github.com/openeverest/openeverest/v2/api/backup/v1alpha1"
	corev1alpha1 "github.com/openeverest/openeverest/v2/api/core/v1alpha1"
	"github.com/openeverest/openeverest/v2/contract/definitions"
	"github.com/openeverest/openeverest/v2/provider-runtime/controller"

	"github.com/openeverest/provider-percona-server-mongodb/internal/common"
)

// maxInstanceNameLength limits cluster names to 22 characters to ensure generated
// resource names (with suffixes like -credentials, -backup-<timestamp>, etc.)
// stay under Kubernetes' Pod name 63-character limit.
const maxInstanceNameLength = 22

// maxVotingMembers is MongoDB's limit on voting members in a replica set.
const maxVotingMembers = 7

var (
	// Minimum resource requirements match OpenEverest v1.
	minStorage = resource.MustParse("1G")
	minCPU     = resource.MustParse("600m") // 600 millicores
	minMemory  = resource.MustParse("512M")
)

// minLimits are the provider's minimum CPU and memory limits.
var minLimits = []struct {
	name corev1.ResourceName
	min  resource.Quantity
}{
	{corev1.ResourceCPU, minCPU},
	{corev1.ResourceMemory, minMemory},
}

// rfc1035Regexp validates RFC1035 compatible names.
// https://kubernetes.io/docs/concepts/overview/working-with-objects/names/#rfc-1035-label-names
var rfc1035Regexp = regexp.MustCompile("^[a-z]([-a-z0-9]{0,61}[a-z0-9])?$")

// supportedServiceTypes are the service types the operator can expose.
var supportedServiceTypes = []corev1.ServiceType{
	corev1.ServiceTypeClusterIP,
	corev1.ServiceTypeLoadBalancer,
	corev1.ServiceTypeNodePort,
}

var componentsPath = field.NewPath("spec", "components")

// Validate checks the rules about the Instance alone. The runtime runs it once
// the Instance matches the topologies, components, versions and parameter
// schemas the Provider declares.
func (p *PSMDBProvider) Validate(in controller.ValidationInput) controller.ValidationResult {
	instance := in.Instance

	errs := validateName(instance.Name)
	errs = append(errs, validateDataSource(instance)...)
	errs = append(errs, validateEngine(instance.Spec.Components)...)
	errs = append(errs, validateHidden(instance.Spec.Components)...)
	errs = append(errs, validateStorageTransition(instance, in.Old)...)
	if instance.GetTopologyType() == "sharded" {
		errs = append(errs, validateShardedTopology(instance, in.Old)...)
	}
	errs = append(errs, validateTLS(instance)...)
	errs = append(errs, validateTLSTransition(instance, in.Old)...)
	errs = append(errs, validateRequestsWithinLimits(instance.Spec.Components)...)

	var warnings []string
	if len(errs) == 0 {
		warnings = legacyStorageWarnings(instance)
	}
	return controller.ValidationResult{Errors: errs, Warnings: warnings}
}

func validateStorageTransition(in, old *corev1alpha1.Instance) field.ErrorList {
	if old == nil {
		return nil
	}

	scaling, err := instanceStorageScalingSpec(in)
	if err != nil || !scaling.EnableVolumeShrink {
		var errs field.ErrorList
		for _, name := range []string{
			common.ComponentEngine,
			common.ComponentHidden,
			common.ComponentConfigServer,
		} {
			_, updatedOK := in.Spec.Components[name]
			oldComponent, oldOK := old.Spec.Components[name]
			// Only a size the stored Instance sets is known here. An unset
			// one may be the fallback of an earlier release, so the volumes
			// themselves are compared at Sync (see holdStorage), which also
			// accepts setting the size they hold.
			if !updatedOK || !oldOK || !hasSize(oldComponent.Storage) {
				continue
			}
			// Hidden members switched off keep no volume to shrink: turning
			// them on again deletes the old volumes first.
			if name == common.ComponentHidden && (oldComponent.Replicas == nil || *oldComponent.Replicas <= 0) {
				continue
			}
			// Compare the size the members get: hidden members that set
			// none get the engine's. A size removed is reported as required.
			updatedSize, ok := dataVolumeSize(in.Spec.Components, name)
			if !ok || updatedSize.Cmp(oldComponent.Storage.Size) >= 0 {
				continue
			}

			errs = append(errs, field.Forbidden(
				componentsPath.Key(name).Child("storage", "size"),
				"storage shrink requires spec.parameters.storageScaling.enableVolumeShrink=true",
			))
		}
		return errs
	}
	return nil
}

// dataVolumeSize is the size of the data volume of the named component's
// members: the size its storage sets, or the engine's for hidden members
// that set none. ok is false when there is none, which only a legacy
// Instance can have (see legacyStorageSize).
func dataVolumeSize(components map[string]corev1alpha1.ComponentSpec, name string) (size resource.Quantity, ok bool) {
	storage := components[name].Storage
	if name == common.ComponentHidden {
		storage = hiddenStorage(components[common.ComponentEngine].Storage, storage)
	}
	if !hasSize(storage) {
		return resource.Quantity{}, false
	}
	return storage.Size, true
}

// storageSizeRequired explains the error of a data-bearing component whose
// storage sets no size.
const storageSizeRequired = "the size of each member's data volume, for example 25Gi; " +
	"OpenEverest picks no size for you"

// legacySizelessStorage reports whether the named component of a stored
// Instance may go on without a storage size, which earlier releases
// accepted.
//
// LEGACY (spec 015, E6; see legacyStorageSize): on an update, it may when the
// stored Instance had no size either; with no Old, when the Instance is
// stored, so has a resourceVersion. provider-runtime runs Validate with no
// Old both at create, where the Instance has no resourceVersion yet, and
// before each Sync, where a plain rule would stop a stored Instance from
// syncing.
//
// TODO(psmdb#224): once the core bump brings the reconcile ratchet
// (openeverest/openeverest#4099), which reports such an error as a
// non-blocking SpecOutdated notice, drop the resourceVersion case and let
// core ratchet the stored Instance.
func legacySizelessStorage(in, old *corev1alpha1.Instance, name string) bool {
	if old != nil {
		return !hasSize(old.Spec.Components[name].Storage)
	}
	return in.ResourceVersion != ""
}

// legacyStorageWarnings warns about a legacy Instance whose config servers
// set no storage size. At admission the warning reaches the client; before a
// Sync, provider-runtime records it as a ValidationWarning Event.
//
// LEGACY (spec 015, E6; see legacyStorageSize).
func legacyStorageWarnings(in *corev1alpha1.Instance) []string {
	if in.GetTopologyType() != "sharded" || hasSize(in.Spec.Components[common.ComponentConfigServer].Storage) {
		return nil
	}
	path := componentsPath.Key(common.ComponentConfigServer).Child("storage", "size")
	return []string{fmt.Sprintf(reasonStorageSizeRequired+": %s is required from OpenEverest v2.0.0, which picks no size for you: "+
		"set it to the size the volumes of the config servers hold, which the provider logs (10Gi unless they "+
		"were resized); until then they keep that size", path)}
}

// hasSize reports whether storage sets a size.
func hasSize(storage *corev1alpha1.Storage) bool {
	return storage != nil && !storage.Size.IsZero()
}

// ValidateReferences checks the rules that read other objects: the user
// Secret, the source Backup, the TLS certificate Secrets and the running
// PerconaServerMongoDB.
func (p *PSMDBProvider) ValidateReferences(c *controller.Context) (field.ErrorList, error) {
	errs, err := validateUserSecret(c)
	if err != nil {
		return nil, err
	}

	tlsErrs, err := validateTLSReferences(c)
	if err != nil {
		return nil, err
	}
	errs = append(errs, tlsErrs...)

	scheduleErrs, err := validateBackupScheduleParameters(c)
	if err != nil {
		return nil, err
	}
	errs = append(errs, scheduleErrs...)

	return errs, nil
}

// validateName checks the Instance name.
func validateName(name string) field.ErrorList {
	path := field.NewPath("metadata", "name")

	switch {
	case name == "":
		return field.ErrorList{field.Required(path, "")}
	case !rfc1035Regexp.MatchString(name):
		return field.ErrorList{field.Invalid(path, name,
			"must be RFC-1035 compliant (lowercase alphanumeric or '-', start with a letter and end with an alphanumeric)",
		)}
	case len(name) > maxInstanceNameLength:
		return field.ErrorList{field.TooLong(path, name, maxInstanceNameLength)}
	}

	return nil
}

// validateDataSource checks the dataSource fields the Instance carries.
func validateDataSource(in *corev1alpha1.Instance) field.ErrorList {
	ds := in.Spec.DataSource
	path := field.NewPath("spec", "dataSource")

	if ds == nil {
		return nil
	}

	switch ds.Type {
	case backupv1alpha1.DataSourceTypeBackup:
		if ds.Backup == nil {
			return field.ErrorList{field.Required(path.Child("backup"), "")}
		}

		if ds.Backup.BackupRef.Name == "" {
			return field.ErrorList{field.Required(path.Child("backup", "backupRef", "name"), "")}
		}

	case backupv1alpha1.DataSourceTypePointInTime:
		// The credentials must come from live Instance.
		if in.Spec.UserSecretRef != nil {
			return field.ErrorList{field.Forbidden(field.NewPath("spec", "userSecretRef"),
				"must not be set when seeding from an Instance; the credentials are inherited from the source Instance",
			)}
		}
	}

	return nil
}

// validateEngine validates the engine component spec.
func validateEngine(components map[string]corev1alpha1.ComponentSpec) field.ErrorList {
	path := componentsPath.Key(common.ComponentEngine)

	engine, ok := components[common.ComponentEngine]
	if !ok {
		return field.ErrorList{field.Required(path, "")}
	}

	var errs field.ErrorList

	// Unset replicas get the provider's default; unset resources ask for
	// no limits. The storage size is never defaulted: every release since
	// v0.2.0 required it, so no legacy Instance lacks one.
	if engine.Replicas != nil && (*engine.Replicas < 1 || *engine.Replicas%2 == 0) {
		errs = append(errs, field.Invalid(path.Child("replicas"), *engine.Replicas, "must be a positive odd number"))
	}

	switch sizePath := path.Child("storage", "size"); {
	case !hasSize(engine.Storage):
		errs = append(errs, field.Required(sizePath, storageSizeRequired))
	case engine.Storage.Size.Cmp(minStorage) < 0:
		errs = append(errs, field.Invalid(sizePath, engine.Storage.Size.String(),
			"must be at least "+minStorage.String(),
		))
	}

	errs = append(errs, validateLimits(path.Child("resources"), engine.Resources, true)...)
	errs = append(errs, validateService(path, engine.Service)...)

	return errs
}

// memoryLimitRequired explains why a data-bearing component that sets
// resources must set a memory limit.
const memoryLimitRequired = "required when resources is set: mongod without a memory limit sizes its cache " +
	"from the whole node; leave resources unset, or {}, for no requests and no limits"

// validateLimits checks the resources of a data-bearing component: the engine
// or the config servers. Unset resources and {} ask for no requests and no
// limits. Any other value must carry a memory limit; the CPU limit stays
// optional. withMinimums also checks the limits set against the provider's
// minimums.
func validateLimits(path *field.Path, resources *corev1.ResourceRequirements, withMinimums bool) field.ErrorList {
	if resources == nil || (len(resources.Limits) == 0 && len(resources.Requests) == 0) {
		return nil
	}

	limitsPath := path.Child("limits")
	var errs field.ErrorList
	if _, ok := resources.Limits[corev1.ResourceMemory]; !ok {
		errs = append(errs, field.Required(limitsPath.Key(string(corev1.ResourceMemory)), memoryLimitRequired))
	}
	if !withMinimums {
		return errs
	}
	for _, limit := range minLimits {
		if value, ok := resources.Limits[limit.name]; ok && value.Cmp(limit.min) < 0 {
			errs = append(errs, field.Invalid(limitsPath.Key(string(limit.name)), value.String(),
				"must be at least "+limit.min.String(),
			))
		}
	}

	return errs
}

// validateRequestsWithinLimits checks that no component requests more CPU or
// memory than it is limited to, which Kubernetes would refuse for every pod.
// Hidden members are checked with what they take from the engine.
func validateRequestsWithinLimits(components map[string]corev1alpha1.ComponentSpec) field.ErrorList {
	var errs field.ErrorList
	for _, name := range []string{
		common.ComponentEngine,
		common.ComponentHidden,
		common.ComponentConfigServer,
		common.ComponentProxy,
		common.ComponentBackupAgent,
	} {
		component, ok := components[name]
		if !ok {
			continue
		}
		resources := component.Resources
		if name == common.ComponentHidden {
			if component.Replicas == nil || *component.Replicas <= 0 {
				continue
			}
			resources = hiddenResources(components[common.ComponentEngine].Resources, resources)
		}
		if resources == nil {
			continue
		}
		path := componentsPath.Key(name).Child("resources", "requests")
		for _, resourceName := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
			request, hasRequest := resources.Requests[resourceName]
			limit, hasLimit := resources.Limits[resourceName]
			if hasRequest && hasLimit && request.Cmp(limit) > 0 {
				errs = append(errs, field.Invalid(path.Key(string(resourceName)), request.String(),
					fmt.Sprintf("must not exceed the %s limit (%s)", resourceName, limit.String()),
				))
			}
		}
	}
	return errs
}

// validateHidden checks the hidden members. They vote, so together with the
// engine's members they must stay within MongoDB's voting limit; otherwise the
// operator silently takes the vote and priority from some member, possibly one
// that should be able to become primary. Unset resources and storage match the
// engine's. supportedFields keeps their count even, and the sharded topology
// has no hidden members.
func validateHidden(components map[string]corev1alpha1.ComponentSpec) field.ErrorList {
	hidden, ok := components[common.ComponentHidden]
	if !ok || hidden.Replicas == nil {
		return nil
	}
	path := componentsPath.Key(common.ComponentHidden)

	var errs field.ErrorList

	if voting := replsetSize(components[common.ComponentEngine].Replicas) + *hidden.Replicas; voting > maxVotingMembers {
		errs = append(errs, field.Invalid(path.Child("replicas"), *hidden.Replicas, fmt.Sprintf(
			"together with spec.components[engine].replicas must not exceed %d voting members, got %d",
			maxVotingMembers, voting,
		)))
	}

	if hidden.Storage != nil && !hidden.Storage.Size.IsZero() && hidden.Storage.Size.Cmp(minStorage) < 0 {
		errs = append(errs, field.Invalid(path.Child("storage", "size"), hidden.Storage.Size.String(),
			"must be at least "+minStorage.String(),
		))
	}

	if hidden.Resources != nil {
		limitsPath := path.Child("resources", "limits")
		for _, limit := range minLimits {
			if value, ok := hidden.Resources.Limits[limit.name]; ok && !value.IsZero() && value.Cmp(limit.min) < 0 {
				errs = append(errs, field.Invalid(limitsPath.Key(string(limit.name)), value.String(),
					"must be at least "+limit.min.String(),
				))
			}
		}
	}

	return errs
}

// validateShardedTopology checks the components of a sharded cluster. The
// topology requires configServer and proxy, so the runtime has checked they
// are present.
func validateShardedTopology(in, old *corev1alpha1.Instance) field.ErrorList {
	components := in.Spec.Components
	cfgPath := componentsPath.Key(common.ComponentConfigServer)
	path := cfgPath.Child("replicas")
	cfgSrv := components[common.ComponentConfigServer]

	var errs field.ErrorList

	// Unset replicas get the provider's fallback, which satisfies both rules.
	switch {
	case cfgSrv.Replicas == nil:
	case *cfgSrv.Replicas < 1 || *cfgSrv.Replicas%2 == 0:
		errs = append(errs, field.Invalid(path, *cfgSrv.Replicas, "must be a positive odd number"))
	case replsetSize(components[common.ComponentEngine].Replicas) > 1 && *cfgSrv.Replicas < 3:
		// Multi-node setup requires at least 3 replicas for configServer
		errs = append(errs, field.Invalid(path, *cfgSrv.Replicas,
			"must be at least 3 when spec.components[engine].replicas is greater than 1",
		))
	}

	// Releases before v2.0.0 required the config servers' storage but not
	// its size, so a legacy Instance may lack one.
	if !hasSize(cfgSrv.Storage) && !legacySizelessStorage(in, old, common.ComponentConfigServer) {
		errs = append(errs, field.Required(cfgPath.Child("storage", "size"), storageSizeRequired))
	}

	errs = append(errs, validateLimits(cfgPath.Child("resources"), cfgSrv.Resources, false)...)
	errs = append(errs, validateService(componentsPath.Key(common.ComponentProxy), components[common.ComponentProxy].Service)...)

	return errs
}

// validateService checks the service type a component asks for.
func validateService(path *field.Path, service *corev1alpha1.Service) field.ErrorList {
	if service == nil {
		return nil
	}

	for _, t := range supportedServiceTypes {
		if service.ServiceType == t {
			return nil
		}
	}

	return field.ErrorList{field.NotSupported(path.Child("service", "serviceType"), service.ServiceType, supportedServiceTypes)}
}

// userSecretKeys are the credential keys required for restoring from
// an external backup.
var userSecretKeys = []string{
	"MONGODB_BACKUP_USER",
	"MONGODB_BACKUP_PASSWORD",
	"MONGODB_CLUSTER_ADMIN_USER",
	"MONGODB_CLUSTER_ADMIN_PASSWORD",
	"MONGODB_CLUSTER_MONITOR_USER",
	"MONGODB_CLUSTER_MONITOR_PASSWORD",
	"MONGODB_DATABASE_ADMIN_USER",
	"MONGODB_DATABASE_ADMIN_PASSWORD",
	"MONGODB_USER_ADMIN_USER",
	"MONGODB_USER_ADMIN_PASSWORD",
}

// validateUserSecret checks the Secret named by spec.userSecretRef against the
// provider's secret schema, and whether the field is required or forbidden
// given the source Backup.
func validateUserSecret(c *controller.Context) (field.ErrorList, error) {
	ref := c.Instance().Spec.UserSecretRef
	refPath := field.NewPath("spec", "userSecretRef")
	ds := c.Instance().Spec.DataSource

	if ds == nil {
		// Optional for a new instance, but it must fit the schema when set.
		if ref == nil {
			return nil, nil
		}
		_, errs, err := validateUserSecretSchema(c, ref.Name)
		return errs, err
	}
	if ds.Type != backupv1alpha1.DataSourceTypeBackup {
		return nil, nil
	}

	backupPath := field.NewPath("spec", "dataSource", "backup", "backupRef", "name")
	name := ds.Backup.BackupRef.Name
	srcBackup := &backupv1alpha1.Backup{}
	if err := c.Get(srcBackup, name); err != nil {
		if apierrors.IsNotFound(err) {
			return field.ErrorList{field.NotFound(backupPath, name)}, nil
		}
		return nil, fmt.Errorf("get Backup %q: %w", name, err)
	}

	switch srcBackup.Spec.Origin.Type {
	case backupv1alpha1.BackupOriginTypeInstance:
		if ref == nil {
			return nil, nil
		}
		return field.ErrorList{field.Forbidden(refPath,
			"must not be set when seeding from a backup of an Instance; the credentials are inherited from that Instance",
		)}, nil

	case backupv1alpha1.BackupOriginTypeExternal:
		if ref == nil {
			return field.ErrorList{field.Required(refPath,
				"required when seeding from an external backup; it must match the credentials of the Instance that produced the backup",
			)}, nil
		}
		secret, errs, err := validateUserSecretSchema(c, ref.Name)
		if err != nil || len(errs) > 0 {
			return errs, err
		}

		// Without every MONGODB_* key, the operator generates the missing ones
		// and authentication fails after the restore.
		var missing []string
		for _, key := range userSecretKeys {
			if v, ok := secret.Data[key]; ok && string(v) != "" {
				continue
			}
			if v, ok := secret.StringData[key]; ok && v != "" {
				continue
			}
			missing = append(missing, strconv.Quote(key))
		}
		if len(missing) > 0 {
			return field.ErrorList{field.Invalid(refPath.Child("name"), ref.Name, "missing "+strings.Join(missing, ", "))}, nil
		}
		return nil, nil

	default:
		return field.ErrorList{field.Invalid(backupPath, name,
			fmt.Sprintf("has an unknown origin type %q", srcBackup.Spec.Origin.Type),
		)}, nil
	}
}

// validateUserSecretSchema fetches the named Secret and checks it against the
// provider's secret schema.
func validateUserSecretSchema(c *controller.Context, name string) (*corev1.Secret, field.ErrorList, error) {
	path := field.NewPath("spec", "userSecretRef", "name")
	secret := &corev1.Secret{}
	if err := c.Get(secret, name); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, field.ErrorList{field.NotFound(path, name)}, nil
		}
		return nil, nil, fmt.Errorf("get user secret %q: %w", name, err)
	}

	providerSpec, err := c.ProviderSpec()
	if err != nil {
		return nil, nil, fmt.Errorf("get provider spec: %w", err)
	}

	if err := definitions.ValidateSecretSchema(secret, providerSpec); err != nil {
		return nil, field.ErrorList{field.Invalid(path, name, err.Error())}, nil
	}

	return secret, nil, nil
}
