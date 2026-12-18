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
	"time"

	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"

	corev1alpha1 "github.com/openeverest/openeverest/v2/api/core/v1alpha1"

	"github.com/openeverest/provider-percona-server-mongodb/definition"
)

func instanceWithVPAParameters(t *testing.T, params definition.VPAParameters) *corev1alpha1.Instance {
	t.Helper()

	raw, err := json.Marshal(definition.Parameters{VPA: &params})
	require.NoError(t, err)

	return &corev1alpha1.Instance{
		Spec: corev1alpha1.InstanceSpec{
			Parameters: &runtime.RawExtension{Raw: raw},
		},
	}
}

func TestInstanceVPASpec(t *testing.T) {
	t.Parallel()

	t.Run("unset parameters disable VPA", func(t *testing.T) {
		t.Parallel()

		spec, err := instanceVPASpec(&corev1alpha1.Instance{})

		require.NoError(t, err)
		assert.Nil(t, spec)
	})

	t.Run("operator defaults are explicit", func(t *testing.T) {
		t.Parallel()

		spec, err := instanceVPASpec(instanceWithVPAParameters(t, definition.VPAParameters{
			Enabled: true,
		}))

		require.NoError(t, err)
		require.NotNil(t, spec)
		assert.True(t, spec.Enabled)
		assert.Equal(t, psmdbv1.VPAUpdateModeOff, spec.UpdateMode)
		assert.Equal(t, psmdbv1.VPAControlledValuesRequestsOnly, spec.ControlledValues)
		assert.Equal(t, 5*time.Minute, spec.StabilizationWindow.Duration)
	})

	t.Run("all parameters are passed to the operator", func(t *testing.T) {
		t.Parallel()

		spec, err := instanceVPASpec(instanceWithVPAParameters(t, definition.VPAParameters{
			Enabled:          true,
			UpdateMode:       definition.VPAUpdateModeAuto,
			ControlledValues: definition.VPAControlledValuesRequestsAndLimits,
			MinAllowed: definition.VPAResourceList{
				"cpu":    "250m",
				"memory": "512Mi",
			},
			MaxAllowed: definition.VPAResourceList{
				"cpu":    "2",
				"memory": "2Gi",
			},
			StabilizationWindow: "30s",
			InPlaceResize:       true,
		}))

		require.NoError(t, err)
		require.NotNil(t, spec)
		assert.True(t, spec.Enabled)
		assert.Equal(t, psmdbv1.VPAUpdateModeAuto, spec.UpdateMode)
		assert.Equal(t, psmdbv1.VPAControlledValuesRequestsAndLimits, spec.ControlledValues)
		assert.Equal(t, "250m", spec.MinAllowed.Cpu().String())
		assert.Equal(t, "512Mi", spec.MinAllowed.Memory().String())
		assert.Equal(t, "2", spec.MaxAllowed.Cpu().String())
		assert.Equal(t, "2Gi", spec.MaxAllowed.Memory().String())
		assert.Equal(t, 30*time.Second, spec.StabilizationWindow.Duration)
		assert.True(t, spec.InPlaceResize)
	})

	t.Run("invalid parameters remain an explicit error", func(t *testing.T) {
		t.Parallel()

		in := &corev1alpha1.Instance{
			Spec: corev1alpha1.InstanceSpec{
				Parameters: &runtime.RawExtension{Raw: []byte(`{"vpa":`)},
			},
		}

		_, err := instanceVPASpec(in)

		require.ErrorContains(t, err, "decode parameters")
	})

	t.Run("invalid quantities remain an explicit error", func(t *testing.T) {
		t.Parallel()

		_, err := instanceVPASpec(instanceWithVPAParameters(t, definition.VPAParameters{
			Enabled:    true,
			MinAllowed: definition.VPAResourceList{"memory": "lots"},
		}))

		require.ErrorContains(t, err, "parse vpa.minAllowed")
	})
}
