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

// Package common defines shared constants for the PSMDB provider.
package common

// Component name constants for PSMDB.
// These are used throughout the reconciliation code to reference
// components by name consistently.
const (
	ComponentEngine       = "engine"
	ComponentHidden       = "hidden"
	ComponentConfigServer = "configServer"
	ComponentProxy        = "proxy"
	ComponentBackupAgent  = "backupAgent"

	ComponentTypeMongod = "mongod"
	ComponentTypeBackup = "backup"
)

// Values of the engine's storageReclaimPolicy parameter.
const (
	// StorageReclaimPolicyRetain keeps the data volumes when the Instance is
	// deleted.
	StorageReclaimPolicyRetain = "Retain"
	// StorageReclaimPolicyDelete removes the data volumes together with the
	// Instance. This is the default.
	StorageReclaimPolicyDelete = "Delete"
)
