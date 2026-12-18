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

// Package definition contains shared types used across the provider definition.
//
// +k8s:openapi-gen=true
package definition

// TopologyType defines the type of deployment topology.
type TopologyType string

const (
	// TopologyTypeReplicaSet represents a replica set topology.
	TopologyTypeReplicaSet TopologyType = "replicaSet"
	// TopologyTypeSharded represents a sharded cluster topology.
	TopologyTypeSharded TopologyType = "sharded"
)

// Parameters defines instance-wide structured parameters that apply to the
// entire cluster (Instance.spec.parameters).
type Parameters struct {
	// TLS configures encryption in transit, between clients and the instance
	// and between its members.
	// +optional
	TLS *TLSParameters `json:"tls,omitempty"`

	// StorageScaling configures PVC resize behavior.
	// +optional
	StorageScaling *StorageScalingParameters `json:"storageScaling,omitempty"`

	// VPA configures the operator's use of recommendations from externally
	// managed VerticalPodAutoscaler objects.
	// +optional
	VPA *VPAParameters `json:"vpa,omitempty"`
}

// StorageScalingParameters configures operator-managed storage resizing.
type StorageScalingParameters struct {
	// EnableVolumeShrink permits decreasing PVC requests. The operator
	// replaces and resynchronizes each volume one member at a time.
	// +default=false
	// +optional
	EnableVolumeShrink bool `json:"enableVolumeShrink,omitempty"`

	// MaxDiskUsagePercent caps how full a source volume may be before the
	// operator rejects a shrink operation. Defaults to 80.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=99
	// +optional
	MaxDiskUsagePercent *int `json:"maxDiskUsagePercent,omitempty"`
}

// VPAUpdateMode controls whether recommendations are observed or applied.
// +kubebuilder:validation:Enum=Off;Auto
type VPAUpdateMode string

const (
	VPAUpdateModeOff  VPAUpdateMode = "Off"
	VPAUpdateModeAuto VPAUpdateMode = "Auto"
)

// VPAControlledValues selects the resource fields a recommendation may change.
// +kubebuilder:validation:Enum=RequestsOnly;RequestsAndLimits
type VPAControlledValues string

const (
	VPAControlledValuesRequestsOnly      VPAControlledValues = "RequestsOnly"
	VPAControlledValuesRequestsAndLimits VPAControlledValues = "RequestsAndLimits"
)

// VPAResourceList is a set of resource quantity strings, such as
// cpu: "250m" and memory: "512Mi".
type VPAResourceList map[string]string

// VPAParameters configures the PSMDB operator to consume external VPA
// recommendations. The provider never creates VPA objects or their recommender.
type VPAParameters struct {
	// Enabled activates VPA recommendation reading.
	Enabled bool `json:"enabled,omitempty"`

	// UpdateMode records recommendations without changing pods (Off), or
	// applies them through the operator's SmartUpdate strategy (Auto).
	// +default="Off"
	// +optional
	UpdateMode VPAUpdateMode `json:"updateMode,omitempty"`

	// ControlledValues selects whether recommendations change requests only,
	// or requests and the corresponding limits.
	// +default="RequestsOnly"
	// +optional
	ControlledValues VPAControlledValues `json:"controlledValues,omitempty"`

	// MinAllowed sets cluster-wide recommendation floors.
	// +optional
	MinAllowed VPAResourceList `json:"minAllowed,omitempty"`

	// MaxAllowed sets cluster-wide recommendation ceilings.
	// +optional
	MaxAllowed VPAResourceList `json:"maxAllowed,omitempty"`

	// StabilizationWindow is the minimum interval between applied
	// recommendations. Defaults to 5m.
	// +optional
	StabilizationWindow string `json:"stabilizationWindow,omitempty"`

	// InPlaceResize applies VPA recommendations without recreating pods when
	// Kubernetes and the PSMDB operator can resize the running containers.
	// +optional
	InPlaceResize bool `json:"inPlaceResize,omitempty"`
}

// TLSMode controls which connections must use TLS.
// +enum
type TLSMode string

const (
	// TLSModePrefer encrypts traffic between members and accepts clients with
	// or without TLS. The default.
	TLSModePrefer TLSMode = "preferTLS"
	// TLSModeRequire encrypts all traffic and rejects clients without TLS.
	TLSModeRequire TLSMode = "requireTLS"
	// TLSModeDisabled turns TLS off. It can only be chosen when the instance
	// is created.
	TLSModeDisabled TLSMode = "disabled"
)

// TLSParameters configures TLS for the instance. The certificates come from,
// in order of precedence: the certificate secrets, the cert-manager issuer,
// or else are generated (through cert-manager when it is installed).
// Certificates and issuer can only be set when the instance is created.
type TLSParameters struct {
	// Mode controls which connections must use TLS.
	// +default="preferTLS"
	// +optional
	Mode TLSMode `json:"mode,omitempty"`

	// CertificateSecretName names a Secret in the instance namespace with
	// the certificate clients connect to: tls.crt, tls.key and ca.crt. Its
	// subject alternative names must cover the instance's service and pod
	// names.
	// +optional
	CertificateSecretName string `json:"certificateSecretName,omitempty"`

	// InternalCertificateSecretName names a Secret in the instance
	// namespace with the certificate members authenticate each other with,
	// in the same format. Defaults to the certificate secret.
	// +optional
	InternalCertificateSecretName string `json:"internalCertificateSecretName,omitempty"`

	// Issuer is the cert-manager issuer that signs the instance's
	// certificates, instead of a self-signed CA created for the instance.
	// The issuer must write its CA certificate to ca.crt, as the CA and
	// Vault issuers do.
	// +optional
	Issuer *IssuerReference `json:"issuer,omitempty"`

	// AdditionalNames are DNS names the certificates would be valid for
	// besides the instance's in-cluster names, such as an external name
	// clients connect to. Not supported yet: the Percona Operator for
	// MongoDB can't add names to the certificates it requests
	// (https://perconadev.atlassian.net/browse/K8SPSMDB-1228), so it is
	// rejected. Meanwhile, issue a certificate with the names and set
	// certificateSecretName.
	// +optional
	AdditionalNames []string `json:"additionalNames,omitempty"`
}

// IssuerKind is the kind of a cert-manager issuer.
// +enum
type IssuerKind string

const (
	// IssuerKindIssuer is an Issuer in the instance namespace.
	IssuerKindIssuer IssuerKind = "Issuer"
	// IssuerKindClusterIssuer is a cluster-wide ClusterIssuer.
	IssuerKindClusterIssuer IssuerKind = "ClusterIssuer"
)

// IssuerReference refers to a cert-manager issuer.
type IssuerReference struct {
	// Name of the issuer.
	// +optional
	Name string `json:"name,omitempty"`

	// Kind of the issuer: Issuer or ClusterIssuer, or the kind of an
	// external issuer of group, such as AWSPCAClusterIssuer.
	// +default="Issuer"
	// +optional
	Kind IssuerKind `json:"kind,omitempty"`

	// Group is the API group of an external issuer, such as
	// awspca.cert-manager.io.
	// +default="cert-manager.io"
	// +optional
	Group string `json:"group,omitempty"`
}
