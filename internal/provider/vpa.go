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
	"time"

	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	corev1alpha1 "github.com/openeverest/openeverest/v2/api/core/v1alpha1"

	"github.com/openeverest/provider-percona-server-mongodb/definition"
)

const defaultVPAStabilizationWindow = 5 * time.Minute

func instanceVPASpec(in *corev1alpha1.Instance) (*psmdbv1.VPASpec, error) {
	params := definition.Parameters{}
	if raw := in.Spec.Parameters; raw != nil && len(raw.Raw) > 0 {
		if err := json.Unmarshal(raw.Raw, &params); err != nil {
			return nil, fmt.Errorf("decode parameters: %w", err)
		}
	}
	if params.VPA == nil {
		return nil, nil
	}

	mode := params.VPA.UpdateMode
	if mode == "" {
		mode = definition.VPAUpdateModeOff
	}
	controlledValues := params.VPA.ControlledValues
	if controlledValues == "" {
		controlledValues = definition.VPAControlledValuesRequestsOnly
	}
	window := metav1.Duration{Duration: defaultVPAStabilizationWindow}
	if params.VPA.StabilizationWindow != "" {
		duration, err := time.ParseDuration(params.VPA.StabilizationWindow)
		if err != nil {
			return nil, fmt.Errorf("parse vpa.stabilizationWindow: %w", err)
		}
		window.Duration = duration
	}
	minAllowed, err := parseVPAResourceList(params.VPA.MinAllowed)
	if err != nil {
		return nil, fmt.Errorf("parse vpa.minAllowed: %w", err)
	}
	maxAllowed, err := parseVPAResourceList(params.VPA.MaxAllowed)
	if err != nil {
		return nil, fmt.Errorf("parse vpa.maxAllowed: %w", err)
	}

	return &psmdbv1.VPASpec{
		Enabled:             params.VPA.Enabled,
		UpdateMode:          psmdbv1.VPAUpdateMode(mode),
		ControlledValues:    psmdbv1.VPAControlledValues(controlledValues),
		MinAllowed:          minAllowed,
		MaxAllowed:          maxAllowed,
		StabilizationWindow: window,
		InPlaceResize:       params.VPA.InPlaceResize,
	}, nil
}

func parseVPAResourceList(in definition.VPAResourceList) (corev1.ResourceList, error) {
	if len(in) == 0 {
		return nil, nil
	}

	out := make(corev1.ResourceList, len(in))
	for name, raw := range in {
		quantity, err := resource.ParseQuantity(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		out[corev1.ResourceName(name)] = quantity
	}
	return out, nil
}
