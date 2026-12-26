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
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/openeverest/openeverest/v2/provider-runtime/controller"
)

// pmmAdminParams returns the pmm-admin flags that label the instance's metrics
// in PMM, so consumers can scope queries to one instance. Label names follow
// the Prometheus form of the pod labels (core_openeverest_io_instance), and
// namespace matches the label on Kubernetes metrics in PMM. The operator runs
// pmm-admin through a shell; Kubernetes names need no quoting.
func pmmAdminParams(c *controller.Context, component string) string {
	labels := []string{
		"namespace=" + c.Namespace(),
		prometheusLabelName(controller.InstanceLabel) + "=" + c.Name(),
	}
	if component != "" {
		labels = append(labels, prometheusLabelName(controller.ComponentLabel)+"="+component)
	}
	return "--custom-labels=" + strings.Join(labels, ",")
}

var invalidPrometheusLabelChars = regexp.MustCompile(`[^a-zA-Z0-9_]`)

// prometheusLabelName converts a Kubernetes label key to a valid Prometheus
// label name the way Prometheus does for Kubernetes service discovery.
func prometheusLabelName(key string) string {
	return invalidPrometheusLabelChars.ReplaceAllString(key, "_")
}

// applySecretData server-side applies data to the secret name, leaving every
// other key alone. The secret is usually not the Instance's: the operator
// generates the users secret, ensureUserSecret and
// ensureDataSourceCredentials create it without an owner, and OpenEverest v1
// leaves one behind for every cluster it ran. So the provider writes into it
// without taking it over (ApplyShared), and an owner reference to the
// Instance the secret already has stays. Only when the secret does not exist
// yet, as on the first Sync of an Instance created with PMM, is it created
// with the Instance as its controller (Apply); the operator then adds its
// keys to it.
func applySecretData(c *controller.Context, name string, data map[string][]byte) error {
	err := c.ApplyShared(&corev1.Secret{ObjectMeta: c.ObjectMeta(name), Data: data})
	if !apierrors.IsNotFound(err) {
		return err
	}
	return c.Apply(&corev1.Secret{ObjectMeta: c.ObjectMeta(name), Data: data})
}

// removeSecretData removes the key the provider applied to the secret by
// applying the secret without it, which leaves every other key alone.
func removeSecretData(c *controller.Context, name, key string) error {
	secret := &corev1.Secret{}
	if err := c.Get(secret, name); apierrors.IsNotFound(err) {
		return nil
	} else if err != nil {
		return fmt.Errorf("failed to get secret %s: %w", name, err)
	}
	if _, ok := secret.Data[key]; !ok {
		return nil
	}
	// Deleted since the read: nothing left to remove.
	if err := c.ApplyShared(&corev1.Secret{ObjectMeta: c.ObjectMeta(name)}); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}
