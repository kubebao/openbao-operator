package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	openbaotest "github.com/kubebao/openbao-operator/internal/platform/testutil/openbao"
	"github.com/kubebao/openbao-operator/internal/port/blobstore"
)

const progressTestSnapshot = "complete-snapshot"

// Every line must match. Names, addresses, keys and error text have no place in the format.
var progressLine = regexp.MustCompile(`^backup progress: phase=(snapshot|upload|object_metadata|cleanup)` +
	` status=(started|((completed|failed|running) elapsed=[0-9.hms]+` +
	`( bytes=[0-9]+( waiting_for=(openbao|snapshot|storage|upload))?)?` +
	`( last_completed=(none|snapshot|upload|object_metadata))?))$`)

func progressLines(t *testing.T, out *bytes.Buffer) []string {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	out.Reset()
	for _, line := range lines {
		require.Regexp(t, progressLine, line)
	}
	return lines
}

// stallingBackupStore pauses at one point of an otherwise successful upload.
type stallingBackupStore struct {
	backupFlowBlobStore
	beforeRead, afterRead, beforeHead func()
}

func (s *stallingBackupStore) Upload(ctx context.Context, key string, body io.Reader) error {
	s.beforeRead()
	err := s.backupFlowBlobStore.Upload(ctx, key, body)
	s.afterRead()
	return err
}

func (s *stallingBackupStore) Head(ctx context.Context, key string) (*blobstore.ObjectInfo, error) {
	s.beforeHead()
	return s.backupFlowBlobStore.Head(ctx, key)
}

func TestBackupProgressIdentifiesStalledPhase(t *testing.T) {
	const uploadedBytes = "17"
	for _, tt := range []struct {
		stall string
		want  []string
	}{
		{"openbao before data", []string{
			"phase=snapshot status=running elapsed=9m30s bytes=0 waiting_for=openbao last_completed=none",
			"phase=upload status=running elapsed=9m30s bytes=0 waiting_for=snapshot last_completed=none",
		}},
		{"openbao during data", []string{
			"phase=snapshot status=running elapsed=9m30s bytes=8 waiting_for=openbao last_completed=none",
			"phase=upload status=running elapsed=9m30s bytes=8 waiting_for=snapshot last_completed=none",
		}},
		{"storage before data", []string{
			"phase=snapshot status=running elapsed=9m30s bytes=0 waiting_for=upload last_completed=none",
			"phase=upload status=running elapsed=9m30s bytes=0 waiting_for=storage last_completed=none",
		}},
		{"storage after data", []string{
			"phase=upload status=running elapsed=9m30s bytes=" + uploadedBytes + " waiting_for=storage last_completed=snapshot",
		}},
		{"object metadata", []string{
			"phase=object_metadata status=running elapsed=9m30s last_completed=upload",
		}},
	} {
		t.Run(tt.stall, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				stallAt := func(point string) func() {
					return func() {
						if point == tt.stall {
							<-release
						}
					}
				}
				source := &openbaotest.MockClusterActions{SnapshotFunc: func(_ context.Context, w io.Writer) error {
					stallAt("openbao before data")()
					if _, err := io.WriteString(w, progressTestSnapshot[:8]); err != nil {
						return err
					}
					stallAt("openbao during data")()
					_, err := io.WriteString(w, progressTestSnapshot[8:])
					return err
				}}
				store := &stallingBackupStore{
					beforeRead: stallAt("storage before data"),
					afterRead:  stallAt("storage after data"),
					beforeHead: stallAt("object metadata"),
				}

				var out bytes.Buffer
				progress := newBackupProgress(&out)
				stop := progress.report()
				type result struct {
					info *blobstore.ObjectInfo
					err  error
				}
				results := make(chan result, 1)
				go func() {
					info, err := publishBackupSnapshot(t.Context(), observedSnapshotSource{source, progress},
						observedBackupStore{store, progress}, "secret-key")
					results <- result{info, err}
				}()

				time.Sleep(9*time.Minute + 45*time.Second)
				synctest.Wait()
				lines := progressLines(t, &out)
				last := lines[len(lines)-len(tt.want):]
				// Snapshot and upload start concurrently, so either can be listed first.
				for i := range tt.want {
					tt.want[i] = "backup progress: " + tt.want[i]
				}
				require.ElementsMatch(t, tt.want, last)

				close(release)
				got := <-results
				require.NoError(t, got.err)
				require.Equal(t, int64(len(progressTestSnapshot)), got.info.Size)
				require.Equal(t, progressTestSnapshot, string(store.object))
				require.Empty(t, store.deleted)
				stop()
				lines = progressLines(t, &out)
				require.Contains(t, lines[len(lines)-1], "phase=object_metadata status=completed")
			})
		})
	}
}

func TestBackupProgressReportsFailureWithoutErrorText(t *testing.T) {
	t.Parallel()

	uploadErr := errors.New("https://storage.example/secret-key: denied")
	source := &openbaotest.MockClusterActions{SnapshotFunc: func(_ context.Context, w io.Writer) error {
		_, err := io.WriteString(w, progressTestSnapshot)
		return err
	}}
	store := &backupFlowBlobStore{uploadErr: uploadErr}
	var out bytes.Buffer
	progress := newBackupProgress(&out)

	_, err := publishBackupSnapshot(t.Context(), observedSnapshotSource{source, progress},
		observedBackupStore{store, progress}, "secret-key")

	require.ErrorIs(t, err, errStorageCategory)
	require.ErrorIs(t, err, uploadErr)
	require.Equal(t, []string{"secret-key"}, store.deleted)
	lines := strings.Join(progressLines(t, &out), "\n")
	require.Contains(t, lines, "phase=upload status=failed")
	require.Contains(t, lines, "phase=cleanup status=completed")
	require.NotContains(t, lines, "phase=object_metadata")
}

func TestBackupProgressBoundsReports(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		progress := newBackupProgress(&out)
		stop := progress.report()
		finish := progress.start("object_metadata", nil)
		time.Sleep(24 * time.Hour)
		synctest.Wait()
		finish(nil)
		stop()
		lines := progressLines(t, &out)
		require.Len(t, lines, backupProgressMaxReports+2)
		require.Contains(t, lines[len(lines)-1], "status=completed elapsed=24h0m0s")
	})
}
