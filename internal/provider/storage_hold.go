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
	"strings"

	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openeverest/openeverest/v2/provider-runtime/controller"

	"github.com/openeverest/provider-percona-server-mongodb/internal/common"
)

// reasonStorageResizeRejected is the status word of an Instance whose data
// volumes can't take the size it asks for.
const reasonStorageResizeRejected = "StorageResizeRejected"

// reasonStorageSizeRequired marks the hold of a legacy Instance whose storage
// sets no size (see legacyStorageSize). It is logged, never reported as a
// problem: the cluster runs as it did.
const reasonStorageSizeRequired = "StorageSizeRequired"

// dataClaimPrefix starts the name of the PVCs holding mongod's data, as
// opposed to its logs.
const dataClaimPrefix = "mongod-data-"

// storageHold is a component whose data volumes Sync keeps at the size they
// hold, because the operator can't give them the size the Instance asks for.
// Left to it, the operator would revert the size in the PerconaServerMongoDB
// object and Sync would apply it again, forever.
type storageHold struct {
	component string
	held      resource.Quantity
	reason    string
	message   string
}

// holdStorage compares the size each data-bearing component asks for with
// the volumes its members hold, and returns the components whose volumes
// can't take it:
//
//   - a larger size, on a StorageClass that can't expand volumes;
//   - a smaller size, while volume shrink is off;
//   - no size at all, on a legacy Instance: its volumes keep the size they
//     hold, whatever an earlier release gave them, so nothing is resized on
//     upgrade.
//
// live is the running cluster (see volumeComponents).
func holdStorage(c *controller.Context, live *psmdbv1.PerconaServerMongoDB) ([]storageHold, error) {
	scaling, err := instanceStorageScalingSpec(c.Instance())
	if err != nil {
		return nil, err
	}

	var holds []storageHold
	for _, component := range volumeComponents(c, live) {
		hold, err := holdComponentStorage(c, live, component.name, component.operatorComponent, scaling.EnableVolumeShrink)
		if err != nil {
			return nil, err
		}
		if hold != nil {
			holds = append(holds, *hold)
		}
	}
	return holds, nil
}

// volumeComponent is a data-bearing component of the Instance and the
// component label the operator puts on its members' volumes.
type volumeComponent struct {
	name              string
	operatorComponent string
}

// volumeComponents lists the components whose volumes Sync and Status
// compare with the Instance: the engine, and the config servers of a sharded
// cluster or the hidden members the running cluster has. Hidden members it
// doesn't run hold no volume that matters, since turning them on deletes the
// old volumes first.
func volumeComponents(c *controller.Context, live *psmdbv1.PerconaServerMongoDB) []volumeComponent {
	components := []volumeComponent{{common.ComponentEngine, naming.ComponentMongod}}
	if isSharded(c) {
		return append(components, volumeComponent{common.ComponentConfigServer, naming.ComponentConfigSrv})
	}
	if live != nil && hiddenRunning(live) && hiddenReplicas(c) > 0 {
		components = append(components, volumeComponent{common.ComponentHidden, naming.ComponentHidden})
	}
	return components
}

// dataClaims lists the PVCs holding the data of the members the operator
// labels with operatorComponent, leaving out their logs and the claims being
// deleted.
func dataClaims(c *controller.Context, operatorComponent string) ([]corev1.PersistentVolumeClaim, error) {
	pvcs := &corev1.PersistentVolumeClaimList{}
	if err := c.List(pvcs, client.MatchingLabels{
		naming.LabelKubernetesInstance:  c.Name(),
		naming.LabelKubernetesComponent: operatorComponent,
	}); err != nil {
		return nil, err
	}
	claims := pvcs.Items[:0]
	for _, pvc := range pvcs.Items {
		if strings.HasPrefix(pvc.Name, dataClaimPrefix) && pvc.DeletionTimestamp.IsZero() {
			claims = append(claims, pvc)
		}
	}
	return claims, nil
}

// withStorageSizes reports the size the volumes of each data-bearing
// component have, the smallest across its members since a resize can be
// partly done. Clients pre-fill a missing storage.size from it and check
// shrinks against it. A component without volumes reports none.
func withStorageSizes(c *controller.Context, live *psmdbv1.PerconaServerMongoDB, status controller.Status) (controller.Status, error) {
	for _, component := range volumeComponents(c, live) {
		claims, err := dataClaims(c, component.operatorComponent)
		if err != nil {
			return controller.Status{}, fmt.Errorf("list the volumes of %s: %w", component.name, err)
		}
		if size, ok := controller.ProvisionedStorageSize(claims); ok {
			status = status.WithStorageSize(component.name, size)
		}
	}
	return status, nil
}

// hiddenRunning reports whether the running cluster has hidden members.
func hiddenRunning(live *psmdbv1.PerconaServerMongoDB) bool {
	for _, rs := range live.Spec.Replsets {
		if rs != nil && rs.Hidden.Enabled {
			return true
		}
	}
	return false
}

func holdComponentStorage(
	c *controller.Context,
	live *psmdbv1.PerconaServerMongoDB,
	name, operatorComponent string,
	shrinkEnabled bool,
) (*storageHold, error) {
	claims, err := dataClaims(c, operatorComponent)
	if err != nil {
		return nil, fmt.Errorf("list the volumes of %s: %w", name, err)
	}

	var held resource.Quantity
	var storageClass *string
	for i := range claims {
		pvc := &claims[i]
		size := pvc.Status.Capacity[corev1.ResourceStorage]
		if size.IsZero() {
			size = pvc.Spec.Resources.Requests[corev1.ResourceStorage]
		}
		if size.Cmp(held) > 0 {
			held = size
			storageClass = pvc.Spec.StorageClassName
		}
	}
	requested, sized := dataVolumeSize(c.Instance().Spec.Components, name)
	switch {
	case !sized && name == common.ComponentConfigServer:
		return legacyHold(live, name, held), nil
	case !sized, held.IsZero():
		// Validate requires the engine's size, which hidden members
		// take when they set none.
		return nil, nil
	}

	sizePath := componentsPath.Key(name).Child("storage", "size")
	switch requested.Cmp(held) {
	case 0:
		return nil, nil
	case -1:
		if shrinkEnabled {
			return nil, nil
		}
		return &storageHold{
			component: name,
			held:      held,
			reason:    reasonStorageResizeRejected,
			message: fmt.Sprintf("spec.components[%s] asks for %s of storage, but its volumes hold %s and "+
				"spec.parameters.storageScaling.enableVolumeShrink is off; set %s to %s, or enable volume shrink",
				name, requested.String(), held.String(), sizePath, held.String()),
		}, nil
	}

	expandable, err := storageClassExpands(c, storageClass)
	if err != nil || expandable {
		return nil, err
	}
	return &storageHold{
		component: name,
		held:      held,
		reason:    reasonStorageResizeRejected,
		message: fmt.Sprintf("spec.components[%s] asks for %s of storage, but its volumes hold %s and "+
			"StorageClass %s can't expand volumes; set %s to %s, or move to a StorageClass that allows volume expansion",
			name, requested.String(), held.String(), *storageClass, sizePath, held.String()),
	}, nil
}

// legacyHold keeps the volumes of a component whose storage sets no size at
// the size they hold: the largest volume, else the size the running cluster
// asks for, else legacyStorageSize.
//
// LEGACY (spec 015, E6; see legacyStorageSize). Only the config servers of a
// sharded Instance written before v2.0.0 can lack a size: Validate has
// required the engine's since v0.2.0, and hidden members take the engine's.
func legacyHold(live *psmdbv1.PerconaServerMongoDB, name string, held resource.Quantity) *storageHold {
	if held.IsZero() {
		held = liveDataVolumeSize(live, name)
	}
	if held.IsZero() {
		held = legacyStorageSize.DeepCopy()
	}
	path := componentsPath.Key(name).Child("storage", "size")
	return &storageHold{
		component: name,
		held:      held,
		reason:    reasonStorageSizeRequired,
		message: fmt.Sprintf("%s is required from OpenEverest v2.0.0, which picks no size for you; "+
			"the volumes keep the %s they hold until you set %s to %s",
			path, held.String(), path, held.String()),
	}
}

// liveDataVolumeSize is the data volume size the running cluster asks for
// on the named component's members, zero when there is none.
func liveDataVolumeSize(live *psmdbv1.PerconaServerMongoDB, name string) resource.Quantity {
	if live == nil {
		return resource.Quantity{}
	}
	var volume *psmdbv1.VolumeSpec
	switch name {
	case common.ComponentConfigServer:
		if cfg := live.Spec.Sharding.ConfigsvrReplSet; cfg != nil {
			volume = cfg.VolumeSpec
		}
	case common.ComponentEngine:
		if len(live.Spec.Replsets) > 0 && live.Spec.Replsets[0] != nil {
			volume = live.Spec.Replsets[0].VolumeSpec
		}
	}
	if volume == nil || volume.PersistentVolumeClaim.PersistentVolumeClaimSpec == nil {
		return resource.Quantity{}
	}
	return volume.PersistentVolumeClaim.Resources.Requests[corev1.ResourceStorage]
}

// storageClassExpands reports whether the named StorageClass allows volume
// expansion. A class that isn't named or can't be read is left to the
// operator, which reports what goes wrong.
func storageClassExpands(c *controller.Context, name *string) (bool, error) {
	if name == nil || *name == "" {
		return true, nil
	}
	class := &storagev1.StorageClass{}
	if err := c.Client().Get(c.Context(), client.ObjectKey{Name: *name}, class); err != nil {
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, fmt.Errorf("get StorageClass %q: %w", *name, err)
	}
	return class.AllowVolumeExpansion != nil && *class.AllowVolumeExpansion, nil
}

// applyStorageHolds keeps the volumes of every held component at the size
// they hold.
func applyStorageHolds(psmdb *psmdbv1.PerconaServerMongoDB, holds []storageHold) {
	set := func(volume *psmdbv1.VolumeSpec, size resource.Quantity) {
		if volume == nil || volume.PersistentVolumeClaim.PersistentVolumeClaimSpec == nil {
			return
		}
		volume.PersistentVolumeClaim.Resources.Requests[corev1.ResourceStorage] = size.DeepCopy()
	}
	for _, hold := range holds {
		switch hold.component {
		case common.ComponentEngine:
			for _, rs := range psmdb.Spec.Replsets {
				set(rs.VolumeSpec, hold.held)
			}
		case common.ComponentHidden:
			for _, rs := range psmdb.Spec.Replsets {
				if rs.Hidden.Enabled {
					set(rs.Hidden.VolumeSpec, hold.held)
				}
			}
		case common.ComponentConfigServer:
			if cfg := psmdb.Spec.Sharding.ConfigsvrReplSet; cfg != nil {
				set(cfg.VolumeSpec, hold.held)
			}
		}
	}
}
