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

	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/percona/percona-server-mongodb-operator/pkg/naming"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/openeverest/openeverest/v2/api/core/v1alpha1"
	"github.com/openeverest/openeverest/v2/provider-runtime/controller"

	"github.com/openeverest/provider-percona-server-mongodb/internal/common"
)

func reclaimContext(t *testing.T, parameters string, finalizers ...string) *controller.Context {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1alpha1.AddToScheme(scheme))
	require.NoError(t, psmdbv1.SchemeBuilder.AddToScheme(scheme))

	engine := corev1alpha1.ComponentSpec{}
	if parameters != "" {
		engine.Parameters = &runtime.RawExtension{Raw: []byte(parameters)}
	}
	in := &corev1alpha1.Instance{
		ObjectMeta: metav1.ObjectMeta{Name: "my-mongo", Namespace: "db"},
		Spec: corev1alpha1.InstanceSpec{
			Components: map[string]corev1alpha1.ComponentSpec{common.ComponentEngine: engine},
		},
	}
	psmdb := &psmdbv1.PerconaServerMongoDB{
		ObjectMeta: metav1.ObjectMeta{Name: "my-mongo", Namespace: "db", Finalizers: finalizers},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(in, psmdb).Build()
	return controller.NewContext(context.Background(), cl, in, "psmdb")
}

func TestStorageReclaimPolicy(t *testing.T) {
	t.Parallel()

	const (
		inOrder   = naming.FinalizerDeletePSMDBPodsInOrder
		deletePVC = naming.FinalizerDeletePVC
	)
	tests := []struct {
		name       string
		parameters string
		finalizers []string
		want       []string
	}{
		{name: "unset deletes", finalizers: []string{inOrder}, want: []string{inOrder, deletePVC}},
		{name: "retain drops the finalizer", parameters: `{"storageReclaimPolicy":"Retain"}`, finalizers: []string{inOrder, deletePVC}, want: []string{inOrder}},
		{name: "switch back to delete", parameters: `{"storageReclaimPolicy":"Delete"}`, finalizers: []string{inOrder}, want: []string{inOrder, deletePVC}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := reclaimContext(t, tt.parameters, tt.finalizers...)
			require.NoError(t, syncReclaimPolicy(c))

			got := &psmdbv1.PerconaServerMongoDB{}
			require.NoError(t, c.Get(got, "my-mongo"))
			assert.Equal(t, tt.want, got.Finalizers)
		})
	}
}

// The policy can change right before the Instance is deleted, so Cleanup has to
// apply it before deleting the cluster.
func TestCleanupAppliesStorageReclaimPolicy(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		parameters   string
		finalizer    string
		wantDeletion bool
	}{
		{parameters: `{"storageReclaimPolicy":"Delete"}`, finalizer: naming.FinalizerDeletePSMDBPodsInOrder, wantDeletion: true},
		{parameters: `{"storageReclaimPolicy":"Retain"}`, finalizer: naming.FinalizerDeletePVC},
	} {
		c := reclaimContext(t, tt.parameters, tt.finalizer)
		require.NoError(t, CleanupPSMDB(c))

		got := &psmdbv1.PerconaServerMongoDB{}
		err := c.Client().Get(c.Context(), types.NamespacedName{Namespace: "db", Name: "my-mongo"}, got)
		if !tt.wantDeletion {
			// No finalizer left: the cluster is gone and its volumes stay.
			assert.True(t, apierrors.IsNotFound(err), "%s: %v", tt.parameters, err)
			continue
		}
		require.NoError(t, err)
		assert.False(t, got.DeletionTimestamp.IsZero())
		assert.Contains(t, got.Finalizers, naming.FinalizerDeletePVC)
	}
}
