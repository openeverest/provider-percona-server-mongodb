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
	"fmt"

	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"

	corev1alpha1 "github.com/openeverest/openeverest/v2/api/core/v1alpha1"

	"github.com/openeverest/provider-percona-server-mongodb/definition"
)

func instanceStorageScalingSpec(in *corev1alpha1.Instance) (*psmdbv1.StorageScalingSpec, error) {
	params := definition.Parameters{}
	if raw := in.Spec.Parameters; raw != nil && len(raw.Raw) > 0 {
		if err := json.Unmarshal(raw.Raw, &params); err != nil {
			return nil, fmt.Errorf("decode parameters: %w", err)
		}
	}

	out := &psmdbv1.StorageScalingSpec{
		EnableVolumeScaling: true,
	}
	if params.StorageScaling == nil {
		return out, nil
	}

	out.EnableVolumeShrink = params.StorageScaling.EnableVolumeShrink
	if params.StorageScaling.MaxDiskUsagePercent != nil {
		out.ShrinkOpts = &psmdbv1.ShrinkOptsSpec{
			MaxDiskUsagePercent: params.StorageScaling.MaxDiskUsagePercent,
		}
	}
	return out, nil
}
