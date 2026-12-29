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
	"encoding/json"
	"testing"

	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	corev1alpha1 "github.com/openeverest/openeverest/v2/api/core/v1alpha1"
	"github.com/openeverest/openeverest/v2/provider-runtime/controller"

	"github.com/openeverest/provider-percona-server-mongodb/definition"
)

// sourceCertificate is the cluster's certificate secret the PBM certificate
// is copied from.
func sourceCertificate(name, cert string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "db"},
		Data: map[string][]byte{
			corev1.TLSCertKey:       []byte(cert),
			corev1.TLSPrivateKeyKey: []byte(cert + "-key"),
			caKey:                   []byte("ca"),
		},
	}
}

// ownedPBMCertificate is a copy the provider made earlier for the Instance
// tlsContext builds.
func ownedPBMCertificate(cert string) *corev1.Secret {
	controls := true
	s := sourceCertificate("my-mongo-pbm", cert)
	s.Type = corev1.SecretTypeTLS
	s.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: corev1alpha1.GroupVersion.String(), Kind: "Instance", Name: "my-mongo", UID: "uid",
		Controller: &controls,
	}}
	return s
}

func TestEnsurePBMCertificate(t *testing.T) {
	t.Parallel()

	userCertificates := &definition.TLSParameters{CertificateSecretName: "my-certs"}

	tests := []struct {
		name    string
		tls     *definition.TLSParameters
		keep    bool
		backups bool
		objs    []client.Object
		// missing is what ensurePBMCertificate reports.
		missing bool
		// want is the tls.crt of my-mongo-pbm afterwards, "" when it must not
		// exist.
		want string
		// owned says whether my-mongo-pbm must be controlled by the Instance.
		owned bool
	}{
		{
			name: "copied from the generated certificate", keep: true, backups: true,
			objs: []client.Object{sourceCertificate("my-mongo-ssl", "generated")},
			want: "generated", owned: true,
		},
		{
			name: "copied from the user's certificate", tls: userCertificates, keep: true, backups: true,
			objs: []client.Object{sourceCertificate("my-certs", "user")},
			want: "user", owned: true,
		},
		{
			name: "left to the operator when it manages the certificates", backups: true,
			objs: []client.Object{sourceCertificate("my-mongo-ssl", "generated")},
		},
		{
			name: "not needed without backups", keep: true,
			objs: []client.Object{sourceCertificate("my-mongo-ssl", "generated")},
		},
		{
			name: "not needed without TLS", tls: &definition.TLSParameters{Mode: definition.TLSModeDisabled}, keep: true, backups: true,
			objs: []client.Object{sourceCertificate("my-mongo-ssl", "generated")},
		},
		{
			name: "missing when the certificate to copy does not exist", tls: userCertificates, keep: true, backups: true,
			missing: true,
		},
		{
			name: "missing when the certificate to copy has no key", keep: true, backups: true,
			objs:    []client.Object{certificateSecret("my-mongo-ssl", corev1.TLSCertKey, caKey)},
			missing: true,
		},
		{
			name: "someone else's secret is left alone", keep: true, backups: true,
			objs: []client.Object{sourceCertificate("my-mongo-ssl", "generated"), sourceCertificate("my-mongo-pbm", "theirs")},
			want: "theirs",
		},
		{
			name: "its own copy follows the certificate", keep: true, backups: true,
			objs: []client.Object{sourceCertificate("my-mongo-ssl", "rotated"), ownedPBMCertificate("generated")},
			want: "rotated", owned: true,
		},
		{
			name: "its own copy follows the certificate once the operator manages it", backups: true,
			objs: []client.Object{sourceCertificate("my-mongo-ssl", "rotated"), ownedPBMCertificate("generated")},
			want: "rotated", owned: true,
		},
		{
			name: "its own copy stays while the certificate cannot be read", tls: userCertificates, keep: true, backups: true,
			objs: []client.Object{ownedPBMCertificate("generated")},
			want: "generated", owned: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := tlsContext(t, tt.tls, "", tt.objs...)
			tls, err := tlsParameters(c)
			require.NoError(t, err)

			missing, err := ensurePBMCertificate(c, tls, tt.keep, tt.backups)
			require.NoError(t, err)
			assert.Equal(t, tt.missing, missing)

			got := &corev1.Secret{}
			err = c.Get(got, "my-mongo-pbm")
			if tt.want == "" {
				assert.True(t, apierrors.IsNotFound(err), "my-mongo-pbm must not exist, got %v", err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, string(got.Data[corev1.TLSCertKey]))
			assert.Equal(t, tt.want+"-key", string(got.Data[corev1.TLSPrivateKeyKey]))
			assert.Equal(t, tt.owned, metav1.IsControlledBy(got, c.Instance()))
			if tt.owned {
				assert.Equal(t, corev1.SecretTypeTLS, got.Type)
				assert.Equal(t, "ca", string(got.Data[caKey]))
			}
		})
	}
}

func TestEnsurePBMCertificateNamedByCluster(t *testing.T) {
	t.Parallel()

	live := runningPSMDB(func(p *psmdbv1.PerconaServerMongoDB) { p.Spec.Secrets.SSLPBM = "custom-pbm" })
	c := tlsContext(t, nil, "", live, sourceCertificate("my-mongo-ssl", "generated"))
	tls, err := tlsParameters(c)
	require.NoError(t, err)

	missing, err := ensurePBMCertificate(c, tls, true, true)
	require.NoError(t, err)
	assert.False(t, missing)

	got := &corev1.Secret{}
	require.NoError(t, c.Get(got, "custom-pbm"))
	assert.Equal(t, "generated", string(got.Data[corev1.TLSCertKey]))
}

func TestHoldCRVersionForPBMSecret(t *testing.T) {
	t.Parallel()

	running := func(crVersion string) *psmdbv1.PerconaServerMongoDB {
		return runningPSMDB(func(p *psmdbv1.PerconaServerMongoDB) { p.Spec.CRVersion = crVersion })
	}
	desired := func() *psmdbv1.PerconaServerMongoDB {
		p := &psmdbv1.PerconaServerMongoDB{}
		p.Spec.CRVersion = "1.24.0"
		return p
	}

	tests := []struct {
		name    string
		missing bool
		objs    []client.Object
		want    string
	}{
		{name: "held while the secret is missing", missing: true, objs: []client.Object{running("1.23.0")}, want: "1.23.0"},
		{name: "raised when the secret is there or not needed", objs: []client.Object{running("1.23.0")}, want: "1.24.0"},
		{name: "unchanged once on 1.24", missing: true, objs: []client.Object{running("1.24.0")}, want: "1.24.0"},
		{name: "a new cluster is not held", missing: true, want: "1.24.0"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := tlsContext(t, nil, "", tt.objs...)
			psmdb := desired()

			require.NoError(t, holdCRVersionForPBMSecret(c, psmdb, tt.missing))

			assert.Equal(t, tt.want, psmdb.Spec.CRVersion)
		})
	}
}

// tlsParametersRaw is spec.parameters carrying tls.
func tlsParametersRaw(t *testing.T, tls definition.TLSParameters) *runtime.RawExtension {
	t.Helper()
	raw, err := json.Marshal(definition.Parameters{TLS: &tls})
	require.NoError(t, err)
	return &runtime.RawExtension{Raw: raw}
}

// heldUpgradeToken approves the crVersion upgrade of the provider release
// heldUpgradeContext installs.
const heldUpgradeToken = "upgrade-to-0.7.1"

// heldUpgradeContext builds a status context for an Instance with the user's
// certificates in my-certs, adopted at crVersion 1.23.1 with backups, under a
// provider release that runs the operator 1.24.0. Sync has run: the crVersion
// upgrade is approved when maintenance approves it.
func heldUpgradeContext(t *testing.T, maintenance *corev1alpha1.MaintenanceSpec, objs ...client.Object) (*controller.Context, *psmdbv1.PerconaServerMongoDB) {
	t.Helper()

	orig := currentNamespace
	currentNamespace = func() (string, error) { return "everest-system", nil }
	t.Cleanup(func() { currentNamespace = orig })

	cluster := replicaSetCluster(func(p *psmdbv1.PerconaServerMongoDB) {
		p.Spec.CRVersion = "1.23.1"
		p.Spec.Backup.Enabled = true
	})
	provider := &corev1alpha1.Provider{
		ObjectMeta: metav1.ObjectMeta{Name: "psmdb"},
		Spec:       corev1alpha1.ProviderSpec{Release: &corev1alpha1.Release{Version: "0.7.1"}},
	}
	operator := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "release-operator", Namespace: "everest-system"},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Image: "percona/percona-server-mongodb-operator:1.24.0"}},
		}}},
	}

	spec := corev1alpha1.InstanceSpec{
		Parameters:  tlsParametersRaw(t, definition.TLSParameters{CertificateSecretName: "my-certs"}),
		Maintenance: maintenance,
	}
	c := statusContextWithSpec(t, spec, nil, append(objs, cluster, provider, operator, rolledOut(statusTestName+"-rs0"))...)

	// What Sync does about the upgrade.
	_, err := convergedCRVersion(c)
	require.NoError(t, err)
	return c, cluster
}

func TestStatusReportsHeldCRVersionUpgrade(t *testing.T) {
	approved := &corev1alpha1.MaintenanceSpec{Approved: heldUpgradeToken}

	t.Run("an approved upgrade held for the PBM certificate is reported", func(t *testing.T) {
		c, _ := heldUpgradeContext(t, approved)

		status, err := StatusPSMDB(c)
		require.NoError(t, err)

		require.Len(t, status.Problems, 1)
		problem := status.Problems[0]
		assert.Equal(t, reasonBackupCertificateMissing, problem.Reason)
		assert.True(t, problem.Terminal, "only a person can provide the certificate")
		assert.Contains(t, problem.Message, heldUpgradeToken)
		assert.Contains(t, problem.Message, "1.23.1 to 1.24.0")
		assert.Contains(t, problem.Message, "Create my-mongo-pbm")
		assert.Contains(t, problem.Message, "Secret my-certs does not exist")
	})

	t.Run("an upgrade awaiting approval is left to pendingMaintenance", func(t *testing.T) {
		c, _ := heldUpgradeContext(t, nil)

		status, err := StatusPSMDB(c)
		require.NoError(t, err)

		assert.Empty(t, status.Problems)
		require.Len(t, c.GetPendingMaintenance(), 1)
		assert.Equal(t, heldUpgradeToken, c.GetPendingMaintenance()[0].ApprovalToken)
	})

	t.Run("nothing is held once the PBM certificate exists", func(t *testing.T) {
		c, _ := heldUpgradeContext(t, approved, sourceCertificate("my-mongo-pbm", "theirs"))

		status, err := StatusPSMDB(c)
		require.NoError(t, err)

		assert.Empty(t, status.Problems)
	})

	t.Run("nothing is held when the certificate can be copied", func(t *testing.T) {
		c, _ := heldUpgradeContext(t, approved, sourceCertificate("my-certs", "user"))

		held, err := heldCRVersionUpgrade(c, mustGetCluster(t, c))
		require.NoError(t, err)

		assert.Empty(t, held)
	})

	t.Run("nothing is held without backups", func(t *testing.T) {
		c, cluster := heldUpgradeContext(t, approved)
		cluster.Spec.Backup.Enabled = false

		held, err := heldCRVersionUpgrade(c, cluster)
		require.NoError(t, err)

		assert.Empty(t, held)
	})

	t.Run("nothing is held once on 1.24", func(t *testing.T) {
		c, cluster := heldUpgradeContext(t, approved)
		cluster.Spec.CRVersion = "1.24.0"

		held, err := heldCRVersionUpgrade(c, cluster)
		require.NoError(t, err)

		assert.Empty(t, held)
	})
}

func mustGetCluster(t *testing.T, c *controller.Context) *psmdbv1.PerconaServerMongoDB {
	t.Helper()
	cluster := &psmdbv1.PerconaServerMongoDB{}
	require.NoError(t, c.Get(cluster, c.Name()))
	return cluster
}

func TestEnqueuePBMCertificateInstance(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		want []reconcile.Request
	}{
		{name: "my-mongo-pbm", want: []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: "db", Name: "my-mongo"}}}},
		{name: "my-mongo-ssl"},
		{name: "-pbm"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: tt.name, Namespace: "db"}}
			assert.Equal(t, tt.want, enqueuePBMCertificateInstance()(context.Background(), secret))
		})
	}
}
