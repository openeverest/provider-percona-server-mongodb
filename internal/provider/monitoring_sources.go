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
	"slices"
	"strings"

	pmm "github.com/openeverest/monitoring-pmm/api"
	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	psmdbnaming "github.com/percona/percona-server-mongodb-operator/pkg/naming"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/yaml"

	commonv1alpha1 "github.com/openeverest/openeverest/v2/api/common/v1alpha1"
	corev1alpha1 "github.com/openeverest/openeverest/v2/api/core/v1alpha1"
	"github.com/openeverest/openeverest/v2/provider-runtime/controller"

	"github.com/openeverest/provider-percona-server-mongodb/internal/common"
)

// pmmIntegration is the integration name declared in the provider's monitoring
// contract and matched by the pmm MonitoringClass.
const pmmIntegration = pmm.IntegrationName

const (
	mongodbLogType = "mongodb/server"
	auditLogType   = "audit"
)

// MonitoringIntegrations implements controller.MonitoringIntegrationsProvider.
func (p *PSMDBProvider) MonitoringIntegrations() []string {
	return []string{pmmIntegration}
}

// MonitoringSources implements controller.MonitoringSourcesProvider. Every
// mongod and mongos pod writes JSON to stdout while it has no file log collector.
// The native stream is published per serving component: engine, hidden members
// when the replica set has them, and for sharded clusters configServer and proxy.
// While a bound class requires metrics, each pod carries a mongodb_exporter
// sidecar and the provider publishes one endpoint per component. While the
// monitor credential is published, the serving mongod components also get a
// connection endpoint.
func (p *PSMDBProvider) MonitoringSources(c *controller.Context) (*corev1alpha1.MonitoringSources, error) {
	psmdb, err := liveEngine(c)
	if err != nil {
		return nil, err
	}
	components := servingComponents(psmdb)
	hiddenServing, err := hiddenMembersServing(c, psmdb)
	if err != nil {
		return nil, err
	}
	if hiddenServing {
		components = append(components, common.ComponentHidden)
	}

	s := &corev1alpha1.MonitoringSources{}
	for _, component := range components {
		types := componentLogTypes(psmdb, component)
		if len(types) == 0 {
			continue
		}
		s.Logs = append(s.Logs, corev1alpha1.LogStream{
			Component: component,
			Kind:      "mongodb",
			PodSelector: map[string]string{
				controller.InstanceLabel:  c.Name(),
				controller.ComponentLabel: component,
			},
			Container: logContainer(component),
			Types:     types,
			Format:    corev1alpha1.LogFormatJSON,
		})
	}
	published, err := monitorCredentialPublished(c)
	if err != nil {
		return nil, err
	}
	if published {
		s.Credentials = []corev1alpha1.MonitoringCredential{{
			Profile:   corev1alpha1.CredentialProfileMonitor,
			SecretRef: commonv1alpha1.SecretRef{Name: monitorSecretName(c)},
		}}
		s.Connections = connectionSources(c, psmdb, components)
	}
	if !hasMetricsExporter(psmdb) {
		return s, nil
	}
	for _, component := range components {
		s.Metrics = append(s.Metrics, corev1alpha1.MetricsEndpoint{
			Component: component,
			Kind:      "mongodb",
			PodSelector: map[string]string{
				controller.InstanceLabel:  c.Name(),
				controller.ComponentLabel: component,
			},
			Port:   intstr.FromString(metricsPortName),
			Path:   metricsPath,
			Scheme: "http",
		})
	}
	return s, nil
}

func logContainer(component string) string {
	switch component {
	case common.ComponentProxy:
		return psmdbnaming.ContainerMongos
	case common.ComponentHidden:
		return psmdbnaming.ContainerHidden
	default:
		return psmdbnaming.ContainerMongod
	}
}

// componentLogTypes reports which records any selected pod in a component
// writes into its mixed container stdout/stderr stream.
func componentLogTypes(psmdb *psmdbv1.PerconaServerMongoDB, component string) []string {
	var configurations []psmdbv1.MongoConfiguration
	switch component {
	case common.ComponentEngine:
		configurations = make([]psmdbv1.MongoConfiguration, 0, len(psmdb.Spec.Replsets))
		for _, rs := range psmdb.Spec.Replsets {
			configurations = append(configurations, rs.Configuration)
		}
	case common.ComponentHidden:
		for _, rs := range psmdb.Spec.Replsets {
			if rs.Hidden.Enabled {
				configurations = append(configurations, rs.Hidden.Configuration)
			}
		}
	case common.ComponentConfigServer:
		if psmdb.Spec.Sharding.ConfigsvrReplSet != nil {
			configurations = append(configurations, psmdb.Spec.Sharding.ConfigsvrReplSet.Configuration)
		}
	case common.ComponentProxy:
		if psmdb.Spec.Sharding.Mongos != nil {
			configurations = append(configurations, psmdb.Spec.Sharding.Mongos.Configuration)
		}
	}

	var server, audit bool
	for _, configuration := range configurations {
		onServer, onAudit := logsOnConsole(configuration)
		server = server || onServer
		audit = audit || onAudit
	}
	var types []string
	if server {
		types = append(types, mongodbLogType)
	}
	if audit {
		types = append(types, auditLogType)
	}
	return types
}

func logsOnConsole(configuration psmdbv1.MongoConfiguration) (server, audit bool) {
	var parsed struct {
		SystemLog struct {
			Destination string `json:"destination"`
		} `json:"systemLog"`
		AuditLog struct {
			Destination string `json:"destination"`
		} `json:"auditLog"`
	}
	if err := yaml.Unmarshal([]byte(configuration), &parsed); err != nil {
		return false, false
	}
	systemDestination := strings.TrimSpace(parsed.SystemLog.Destination)
	return systemDestination == "" || strings.EqualFold(systemDestination, "console"),
		strings.EqualFold(strings.TrimSpace(parsed.AuditLog.Destination), "console")
}

// servingComponents returns the components the operator reports a ready pod
// for, so a rolling restart or scale keeps their endpoints published.
func servingComponents(psmdb *psmdbv1.PerconaServerMongoDB) []string {
	var components []string
	if slices.ContainsFunc(psmdb.Spec.Replsets, func(rs *psmdbv1.ReplsetSpec) bool {
		return psmdb.Status.Replsets[rs.Name].Ready > 0
	}) {
		components = append(components, common.ComponentEngine)
	}
	if !psmdb.Spec.Sharding.Enabled {
		return components
	}
	if psmdb.Status.Replsets[psmdbv1.ConfigReplSetName].Ready > 0 {
		components = append(components, common.ComponentConfigServer)
	}
	if psmdb.Status.Mongos != nil && psmdb.Status.Mongos.Ready > 0 {
		components = append(components, common.ComponentProxy)
	}
	return components
}

// hasMetricsExporter reports whether the engine CR carries the exporter
// sidecar on any replica set; the sidecar is always added to every component
// together.
func hasMetricsExporter(psmdb *psmdbv1.PerconaServerMongoDB) bool {
	for _, rs := range psmdb.Spec.Replsets {
		for _, sc := range rs.Sidecars {
			if sc.Name == metricsExporterContainerName {
				return true
			}
		}
	}
	return false
}

// liveEngine returns the engine CR as it is now, empty before it exists.
func liveEngine(c *controller.Context) (*psmdbv1.PerconaServerMongoDB, error) {
	live := &psmdbv1.PerconaServerMongoDB{}
	if err := c.Get(live, c.Name()); err != nil && !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("get live PerconaServerMongoDB: %w", err)
	}
	return live, nil
}

// metricsExporterRequired says whether the exporter sidecars go on the engine
// pods this pass: when the metrics source policy is Always or a bound class
// requires metrics or, while that is unresolved, when the live CR already
// carries them (removing and re-adding a sidecar would roll the pods twice
// for nothing).
func metricsExporterRequired(c *controller.Context) (bool, error) {
	req, err := c.RequiredSources()
	if err != nil {
		return false, err
	}
	live, err := liveEngine(c)
	if err != nil {
		return false, err
	}
	return req.Metrics.Else(hasMetricsExporter(live)), nil
}

var (
	_ controller.MonitoringSourcesProvider      = (*PSMDBProvider)(nil)
	_ controller.MonitoringIntegrationsProvider = (*PSMDBProvider)(nil)
)
