// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	veleroV1 "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
	coreV1 "k8s.io/api/core/v1"
	metaV1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crFake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/Obmondo/clusteraid/pkg/constants"
)

// newVeleroTestScheme builds a scheme with coreV1 + veleroV1 types.
func newVeleroTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, coreV1.AddToScheme(s))
	require.NoError(t, veleroV1.AddToScheme(s))
	return s
}

func TestCreateBackup(t *testing.T) {
	t.Parallel()

	scheme := newVeleroTestScheme(t)

	tests := []struct {
		name            string
		backupName      string
		interceptCreate func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error
		exists          bool
		wantErr         bool
		wantErrSubstr   string
	}{
		{
			name:       "creates a Velero Backup with the given name",
			backupName: "test-backup",
		},
		{
			name:       "creates a Velero Backup with another name",
			backupName: "pre-upgrade-backup",
		},
		{
			// An earlier run, stopped after this step, created it already.
			name:       "Backup that exists already is fine",
			backupName: "init",
			exists:     true,
		},
		{
			name:       "Create failure returns error",
			backupName: "fail-backup",
			interceptCreate: func(_ context.Context, _ client.WithWatch, _ client.Object, _ ...client.CreateOption) error {
				return fmt.Errorf("internal server error")
			},
			wantErr:       true,
			wantErrSubstr: "failed creating velero backup",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			builder := crFake.NewClientBuilder().
				WithScheme(scheme)
			if tc.exists {
				builder = builder.WithObjects(&veleroV1.Backup{ObjectMeta: metaV1.ObjectMeta{
					Name: tc.backupName, Namespace: constants.NamespaceVelero,
				}})
			}

			if tc.interceptCreate != nil {
				builder = builder.WithInterceptorFuncs(interceptor.Funcs{
					Create: tc.interceptCreate,
				})
			}

			fakeClient := builder.Build()

			err := CreateBackup(context.Background(), tc.backupName, fakeClient)
			if tc.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErrSubstr)
				return
			}
			require.NoError(t, err)

			backup := &veleroV1.Backup{}
			err = fakeClient.Get(context.Background(),
				types.NamespacedName{Name: tc.backupName, Namespace: constants.NamespaceVelero},
				backup,
			)
			require.NoError(t, err)
			assert.Equal(t, tc.backupName, backup.Name)
			assert.Equal(t, constants.NamespaceVelero, backup.Namespace)
		})
	}
}

// A rerun takes the init backup again only when the one an earlier run took failed.
func TestCreateBackupRetakesAFailedOne(t *testing.T) {
	t.Parallel()
	scheme := newVeleroTestScheme(t)

	for _, tc := range []struct {
		phase       veleroV1.BackupPhase
		wantBackups int
	}{
		{veleroV1.BackupPhaseCompleted, 1},
		{veleroV1.BackupPhaseInProgress, 1},
		{veleroV1.BackupPhaseFailed, 2},
		{veleroV1.BackupPhasePartiallyFailed, 2},
	} {
		phase, wantBackups := tc.phase, tc.wantBackups
		t.Run(string(phase), func(t *testing.T) {
			t.Parallel()
			fakeClient := crFake.NewClientBuilder().WithScheme(scheme).WithObjects(&veleroV1.Backup{
				ObjectMeta: metaV1.ObjectMeta{Name: "init", Namespace: constants.NamespaceVelero},
				Status:     veleroV1.BackupStatus{Phase: phase},
			}).Build()

			require.NoError(t, CreateBackup(context.Background(), "init", fakeClient))

			backups := &veleroV1.BackupList{}
			require.NoError(t, fakeClient.List(context.Background(), backups))
			require.Len(t, backups.Items, wantBackups)
			for _, backup := range backups.Items {
				assert.True(t, strings.HasPrefix(backup.Name, "init"), backup.Name)
			}
		})
	}
}
