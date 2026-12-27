// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import _ "embed"

// What a restore Job runs in the image of the backup job. Each ends with 3 when the database
// already has data, and writes why it stopped to the pod's termination message.
var (
	//go:embed restore-scripts/postgres.sh
	postgresRestoreScript string

	//go:embed restore-scripts/mongodb.py
	mongoDBRestoreScript string

	//go:embed restore-scripts/opensearch.py
	openSearchRestoreScript string

	//go:embed restore-scripts/mariadb.sh
	mariaDBRestoreScript string

	//go:embed restore-scripts/mariadb-empty.sh
	mariaDBEmptyScript string
)
