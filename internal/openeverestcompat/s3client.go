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

// provider-sdk migrate wrote this file. It is yours now: change it, or
// replace its calls by the APIs it uses and delete it.

package openeverestcompat

import (
	"context"
	"errors"
	"fmt"

	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"sigs.k8s.io/controller-runtime/pkg/client"

	backupv1 "github.com/openeverest/openeverest/api/v2/backup/v1"
	s3client "github.com/openeverest/openeverest/backupstorageclasses/v2/s3/client"
	"github.com/openeverest/openeverest/provider-runtime/v2/controller"
)

// NewS3Client builds an S3 client for a BackupStorage of the s3 class. It
// reads the credentials and CA bundle the storage references with c, and
// verifies TLS unless the storage turns verification off. It was
// controller.NewS3Client.
func NewS3Client(ctx context.Context, c client.Client, storage *backupv1.BackupStorage) (*awss3.Client, error) {
	if storage == nil {
		return nil, errors.New("nil BackupStorage")
	}
	if err := checkS3Class(storage); err != nil {
		return nil, err
	}
	settings, err := controller.ReadBackupStorage(ctx, c, storage)
	if err != nil {
		return nil, err
	}
	params, creds, err := decodeS3(settings)
	if err != nil {
		return nil, fmt.Errorf("BackupStorage %q: %w", storage.Name, err)
	}
	tlsConfig, err := controller.BackupStorageTLSConfig(ctx, c, storage)
	if err != nil {
		return nil, err
	}
	return s3client.New(params, creds, tlsConfig), nil
}
