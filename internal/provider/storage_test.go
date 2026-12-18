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
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"

	corev1alpha1 "github.com/openeverest/openeverest/v2/api/core/v1alpha1"

	"github.com/openeverest/provider-percona-server-mongodb/definition"
)

func TestInstanceStorageScalingSpec(t *testing.T) {
	t.Parallel()

	t.Run("expansion is always enabled while shrink is opt in", func(t *testing.T) {
		t.Parallel()

		spec, err := instanceStorageScalingSpec(&corev1alpha1.Instance{})

		require.NoError(t, err)
		require.NotNil(t, spec)
		assert.True(t, spec.EnableVolumeScaling)
		assert.False(t, spec.EnableVolumeShrink)
		assert.Nil(t, spec.ShrinkOpts)
	})

	t.Run("shrink and safety threshold are passed to the operator", func(t *testing.T) {
		t.Parallel()

		maxDiskUsage := 75
		raw, err := json.Marshal(definition.Parameters{
			StorageScaling: &definition.StorageScalingParameters{
				EnableVolumeShrink:  true,
				MaxDiskUsagePercent: &maxDiskUsage,
			},
		})
		require.NoError(t, err)

		spec, err := instanceStorageScalingSpec(&corev1alpha1.Instance{
			Spec: corev1alpha1.InstanceSpec{
				Parameters: &runtime.RawExtension{Raw: raw},
			},
		})

		require.NoError(t, err)
		require.NotNil(t, spec)
		assert.True(t, spec.EnableVolumeScaling)
		assert.True(t, spec.EnableVolumeShrink)
		require.NotNil(t, spec.ShrinkOpts)
		assert.Equal(t, 75, *spec.ShrinkOpts.MaxDiskUsagePercent)
	})

	t.Run("invalid parameters remain an explicit error", func(t *testing.T) {
		t.Parallel()

		_, err := instanceStorageScalingSpec(&corev1alpha1.Instance{
			Spec: corev1alpha1.InstanceSpec{
				Parameters: &runtime.RawExtension{Raw: []byte(`{"storageScaling":`)},
			},
		})

		require.ErrorContains(t, err, "decode parameters")
	})
}

func TestValidateStorageTransition(t *testing.T) {
	t.Parallel()

	for _, component := range []string{"engine", "hidden", "configServer"} {
		component := component
		t.Run(component, func(t *testing.T) {
			t.Parallel()

			old := &corev1alpha1.Instance{
				Spec: corev1alpha1.InstanceSpec{
					Components: map[string]corev1alpha1.ComponentSpec{
						component: {
							Storage: &corev1alpha1.Storage{
								Size: resource.MustParse("12Gi"),
							},
						},
					},
				},
			}
			updated := old.DeepCopy()
			updatedComponent := updated.Spec.Components[component]
			updatedComponent.Storage.Size = resource.MustParse("10Gi")
			updated.Spec.Components[component] = updatedComponent

			errs := validateStorageTransition(updated, old)
			require.Len(t, errs, 1)
			assert.Contains(t, errs[0].Detail, "enableVolumeShrink=true")

			enabled, err := json.Marshal(definition.Parameters{
				StorageScaling: &definition.StorageScalingParameters{
					EnableVolumeShrink: true,
				},
			})
			require.NoError(t, err)
			updated.Spec.Parameters = &runtime.RawExtension{Raw: enabled}

			assert.Empty(t, validateStorageTransition(updated, old))
		})
	}
}
