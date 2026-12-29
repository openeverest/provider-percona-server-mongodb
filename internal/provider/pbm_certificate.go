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
	"fmt"
	"slices"
	"strings"

	psmdbv1 "github.com/percona/percona-server-mongodb-operator/pkg/apis/psmdb/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/openeverest/openeverest/v2/provider-runtime/controller"

	"github.com/openeverest/provider-percona-server-mongodb/definition"
)

// pbmSecretCRVersion is the first crVersion whose StatefulSet mounts the
// <cluster>-pbm TLS Secret into the backup agent.
const pbmSecretCRVersion = "1.24.0"

// reasonBackupCertificateMissing: an approved crVersion upgrade is held
// because the backup agents would need a <cluster>-pbm Secret that does not
// exist and that the provider cannot create.
const reasonBackupCertificateMissing = "BackupCertificateMissing"

// The keys of the <cluster>-pbm Secret. The operator reads the client
// certificate from tls.crt and tls.key, and the CA from the cluster's
// certificate secret; ca.crt is copied too, as the operator writes it.
var (
	pbmCertificateRequiredKeys = []string{corev1.TLSCertKey, corev1.TLSPrivateKeyKey}
	pbmCertificateKeys         = []string{corev1.TLSCertKey, corev1.TLSPrivateKeyKey, caKey}
)

// pbmCertificate is what the provider finds about the <cluster>-pbm Secret,
// the TLS client certificate the backup agents and the operator's PBM client
// present to mongod from crVersion 1.24.0 on.
type pbmCertificate struct {
	// name is the Secret's name.
	name string
	// existing is the Secret, nil when it does not exist.
	existing *corev1.Secret
	// source is the cluster's certificate secret, which the Secret is copied
	// from. It is nil when it cannot be copied, and unusable says why.
	source   *corev1.Secret
	unusable string
}

// lookupPBMCertificate reads the <cluster>-pbm Secret and the certificate it
// would be copied from.
func lookupPBMCertificate(c *controller.Context, tls definition.TLSParameters) (pbmCertificate, error) {
	cert := pbmCertificate{name: c.Name() + pbmCertificateSuffix}

	current := &psmdbv1.PerconaServerMongoDB{}
	if err := c.Get(current, c.Name()); err != nil && !apierrors.IsNotFound(err) {
		return cert, fmt.Errorf("fetching current PSMDB CR: %w", err)
	} else if err == nil && current.Spec.Secrets != nil && current.Spec.Secrets.SSLPBM != "" {
		cert.name = current.Spec.Secrets.SSLPBM
	}

	existing := &corev1.Secret{}
	switch err := c.Get(existing, cert.name); {
	case err == nil:
		cert.existing = existing
	case !apierrors.IsNotFound(err):
		return cert, fmt.Errorf("get PBM certificate secret: %w", err)
	}

	sourceName := clientCertificateSecretName(c, tls)
	source := &corev1.Secret{}
	switch err := c.Get(source, sourceName); {
	case apierrors.IsNotFound(err):
		cert.unusable = fmt.Sprintf("Secret %s does not exist", sourceName)
	case err != nil:
		return cert, fmt.Errorf("get certificate secret: %w", err)
	case slices.ContainsFunc(pbmCertificateRequiredKeys, func(k string) bool { return len(source.Data[k]) == 0 }):
		cert.unusable = fmt.Sprintf("Secret %s has no %s or %s", sourceName, corev1.TLSCertKey, corev1.TLSPrivateKeyKey)
	default:
		cert.source = source
	}
	return cert, nil
}

// ensurePBMCertificate creates the <cluster>-pbm Secret when the backup agents
// need it and the operator won't create it, and keeps the one it created in
// step with the cluster's certificate. It reports whether the Secret is needed
// and missing.
//
// The operator creates the Secret itself only when it manages the
// certificates. With certManagementPolicy userProvidedOnly, set to keep the
// certificates the instance already has (see keepCertificates), nothing
// does, and from crVersion 1.24.0 every pod of a cluster with backups would
// fail to mount it. That is every cluster adopted from OpenEverest v1 with
// backups.
//
// The Secret is a copy of the cluster's client-facing certificate: until
// crVersion 1.24.0 the backup agents and the operator presented exactly that
// certificate to mongod, so the copy changes nothing about how they connect.
// The operator 1.24.0 issues them a certificate of their own only to stop
// mongod logging that a client connects with a server certificate, and it
// cannot be issued here: the CA key of a cluster whose certificates the
// operator generated before 1.24.0, or that the user brought, is not
// available.
//
// The copy is owned by the Instance, like the other Secrets the provider
// derives from the cluster's, so it goes with the Instance. A Secret of that
// name the provider did not create, the user's or the operator's, is left
// alone.
func ensurePBMCertificate(c *controller.Context, tls definition.TLSParameters, keep, backups bool) (bool, error) {
	if !tlsEnabled(tls.Mode) {
		return false, nil
	}
	cert, err := lookupPBMCertificate(c, tls)
	if err != nil {
		return false, err
	}

	switch {
	case cert.existing != nil && !metav1.IsControlledBy(cert.existing, c.Instance()):
		return false, nil
	case cert.existing == nil && (!keep || !backups):
		// Not needed, or the operator creates it.
		return false, nil
	case cert.source == nil:
		// A copy made earlier stays until the certificate can be read again.
		return cert.existing == nil, nil
	}

	data := map[string][]byte{}
	for _, k := range pbmCertificateKeys {
		if v := cert.source.Data[k]; len(v) > 0 {
			data[k] = v
		}
	}
	if err := c.Apply(&corev1.Secret{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: c.ObjectMeta(cert.name),
		Type:       corev1.SecretTypeTLS,
		Data:       data,
	}); err != nil {
		return false, fmt.Errorf("apply PBM certificate secret %s: %w", cert.name, err)
	}
	return false, nil
}

// holdCRVersionForPBMSecret keeps the current crVersion while raising it would
// make the pods mount a <cluster>-pbm Secret that is missing and that
// ensurePBMCertificate could not create: the pods would fail with
// FailedMount. Once the Secret exists, the upgrade goes ahead. Status reports
// the hold (see heldCRVersionUpgrade).
func holdCRVersionForPBMSecret(c *controller.Context, psmdb *psmdbv1.PerconaServerMongoDB, pbmMissing bool) error {
	if !pbmMissing || psmdb.Spec.CRVersion == "" {
		return nil
	}
	if versionLessThan(psmdb.Spec.CRVersion, pbmSecretCRVersion) {
		return nil
	}

	current := &psmdbv1.PerconaServerMongoDB{}
	if err := c.Get(current, c.Name()); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("fetching current PSMDB CR: %w", err)
	}
	if current.Spec.CRVersion == "" || !versionLessThan(current.Spec.CRVersion, pbmSecretCRVersion) {
		return nil
	}

	log.FromContext(c.Context()).Info("Holding CRVersion: the PBM TLS secret is missing and cannot be copied from the cluster's certificate",
		"crVersion", current.Spec.CRVersion, "targetCRVersion", psmdb.Spec.CRVersion)
	psmdb.Spec.CRVersion = current.Spec.CRVersion
	return nil
}

// heldCRVersionUpgrade returns what Status reports while
// holdCRVersionForPBMSecret holds an approved crVersion upgrade, "" when it
// doesn't. live is the cluster as Sync left it. Without the report the
// approved upgrade would leave status.pendingMaintenance and the Instance
// would read as ready, while it never happens.
func heldCRVersionUpgrade(c *controller.Context, live *psmdbv1.PerconaServerMongoDB) (string, error) {
	if live.Spec.CRVersion == "" || !versionLessThan(live.Spec.CRVersion, pbmSecretCRVersion) || !live.Spec.Backup.Enabled {
		return "", nil
	}
	tls, err := tlsParameters(c)
	if err != nil || !tlsEnabled(tls.Mode) {
		return "", err
	}
	keep, err := keepCertificates(c, tls)
	if err != nil || !keep {
		return "", err
	}
	operatorVer, err := operatorVersion(c)
	if err != nil || versionLessThan(operatorVer, pbmSecretCRVersion) {
		// Sync holds crVersion when the version is unknown, and logs why.
		return "", nil //nolint:nilerr // see above
	}
	token, err := crVersionUpgradeToken(c, operatorVer)
	if err != nil {
		return "", err
	}
	if !slices.Contains(c.GetApprovedMaintenance(), token) {
		// Not approved: the upgrade is listed in status.pendingMaintenance.
		return "", nil
	}
	cert, err := lookupPBMCertificate(c, tls)
	if err != nil || cert.existing != nil || cert.source != nil {
		// With a certificate to copy from, Sync creates the Secret and
		// doesn't hold.
		return "", err
	}

	return fmt.Sprintf(
		"The approved upgrade %s (engine compatibility version %s to %s) is held: from %s the backup agents need the TLS Secret %s, and it cannot be copied from the cluster's certificate because %s. Create %s with %s, %s and %s, and the upgrade goes ahead.",
		token, live.Spec.CRVersion, operatorVer, pbmSecretCRVersion, cert.name, cert.unusable,
		cert.name, corev1.TLSCertKey, corev1.TLSPrivateKeyKey, caKey), nil
}

// pbmCertificateSuffix ends the name of the PBM certificate Secret.
const pbmCertificateSuffix = "-pbm"

// enqueuePBMCertificateInstance maps a <cluster>-pbm Secret to the Instance of
// that cluster: an Instance whose crVersion upgrade is held for the Secret
// goes ahead once it is created, and nothing else would trigger a Sync. A
// Secret of that name with no Instance behind it enqueues a request that finds
// nothing.
func enqueuePBMCertificateInstance() func(ctx context.Context, obj client.Object) []reconcile.Request {
	return func(_ context.Context, obj client.Object) []reconcile.Request {
		cluster, ok := strings.CutSuffix(obj.GetName(), pbmCertificateSuffix)
		if !ok || cluster == "" {
			return nil
		}
		return []reconcile.Request{{
			NamespacedName: types.NamespacedName{Namespace: obj.GetNamespace(), Name: cluster},
		}}
	}
}
