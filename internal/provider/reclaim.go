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

	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/openeverest/openeverest/v2/provider-runtime/controller"

	"github.com/openeverest/provider-percona-server-mongodb/definition/components"
	"github.com/openeverest/provider-percona-server-mongodb/internal/common"
)

// deletesVolumes reports whether the Instance's data volumes are deleted with
// it. Only an explicit Retain keeps them.
func deletesVolumes(c *controller.Context) bool {
	params := components.EngineParameters{}
	_ = c.TryDecodeComponentParameters(c.Instance().Spec.Components[common.ComponentEngine], &params)
	return params.StorageReclaimPolicy != common.StorageReclaimPolicyRetain
}

// syncReclaimPolicy makes the live cluster's delete-pvc finalizer match the
// storageReclaimPolicy. With the finalizer, the operator deletes the cluster's
// PVCs and the Secrets needed to read them (users, encryption key); without
// it, both are left behind for an Instance of the same name to start on.
//
// Apply alone is not enough to drop the finalizer: it keeps one that another
// field manager owns too.
func syncReclaimPolicy(c *controller.Context) error {
	psmdb := &psmdbv1.PerconaServerMongoDB{}
	if err := c.Get(psmdb, c.Name()); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get PerconaServerMongoDB: %w", err)
	}

	want := deletesVolumes(c)
	if controllerutil.ContainsFinalizer(psmdb, naming.FinalizerDeletePVC) == want {
		return nil
	}
	// Finalizers can't be added to an object that is being deleted.
	if want && !psmdb.DeletionTimestamp.IsZero() {
		return nil
	}

	patch := client.MergeFromWithOptions(psmdb.DeepCopy(), client.MergeFromWithOptimisticLock{})
	if want {
		controllerutil.AddFinalizer(psmdb, naming.FinalizerDeletePVC)
	} else {
		controllerutil.RemoveFinalizer(psmdb, naming.FinalizerDeletePVC)
	}
	if err := c.Client().Patch(c.Context(), psmdb, patch); err != nil {
		return fmt.Errorf("set storage reclaim policy on PerconaServerMongoDB: %w", err)
	}
	return nil
}
