package backup

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"

	"github.com/kubebao/openbao-operator/internal/port/blobstore"
)

func TestParseRetentionMaxAge(t *testing.T) {
	tests := []struct {
		name    string
		maxAge  string
		want    time.Duration
		wantErr bool
	}{
		{
			name:    "empty string",
			maxAge:  "",
			want:    0,
			wantErr: false,
		},
		{
			name:    "7 days",
			maxAge:  "168h",
			want:    168 * time.Hour,
			wantErr: false,
		},
		{
			name:    "30 days",
			maxAge:  "720h",
			want:    720 * time.Hour,
			wantErr: false,
		},
		{
			name:    "1 hour",
			maxAge:  "1h",
			want:    1 * time.Hour,
			wantErr: false,
		},
		{
			name:    "complex duration",
			maxAge:  "24h30m",
			want:    24*time.Hour + 30*time.Minute,
			wantErr: false,
		},
		{
			name:    "invalid format",
			maxAge:  "7 days",
			wantErr: true,
		},
		{
			name:    "negative duration",
			maxAge:  "-24h",
			wantErr: true,
		},
		{
			name:    "zero duration",
			maxAge:  "0s",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseRetentionMaxAge(tt.maxAge)

			if (err != nil) != tt.wantErr {
				t.Errorf("ParseRetentionMaxAge() error = %v, wantErr %v", err, tt.wantErr)
				return
			}

			if tt.wantErr {
				return
			}

			if got != tt.want {
				t.Errorf("ParseRetentionMaxAge() = %v, want %v", got, tt.want)
			}
		})
	}
}

type recordingRetentionStore struct {
	objects            []blobstore.ObjectInfo
	prefixes           []string
	attempted          []string
	batches            int
	listErr, deleteErr error
}

func (s *recordingRetentionStore) List(_ context.Context, prefix string) ([]blobstore.ObjectInfo, error) {
	s.prefixes = append(s.prefixes, prefix)
	return slices.Clone(s.objects), s.listErr
}

func (s *recordingRetentionStore) DeleteBatch(_ context.Context, keys []string) error {
	s.batches++
	s.attempted = append(s.attempted, keys...)
	return s.deleteErr
}

const retentionTestPrefix = "backups/default/cluster/"

func TestRetentionPolicy_NoPolicy(t *testing.T) {
	store := &recordingRetentionStore{}
	result, err := ApplyRetention(t.Context(), logr.Discard(), store, retentionTestPrefix, RetentionPolicy{})
	require.NoError(t, err)
	require.Equal(t, &RetentionResult{}, result)
	require.Empty(t, store.prefixes)
	require.Zero(t, store.batches)
}

// Day seven is exactly at the one-week limit. Days 31 to 33 exceed only the
// combined age limit. Days 34 to 38 exceed both limits.
func checkRetentionPolicy(t *testing.T, policy RetentionPolicy, want RetentionResult, deleteDays ...int) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		now := time.Now().UTC()
		key := func(days int) string {
			return retentionTestPrefix + now.AddDate(0, 0, -days).Format("2006-01-02T15-04-05Z") + "-abcdef01.snap"
		}
		store := &recordingRetentionStore{}
		for _, days := range []int{31, 32, 33, 34, 35, 36, 37, 38, 1, 2, 3, 4, 5, 6, 7} {
			store.objects = append(store.objects, blobstore.ObjectInfo{Key: key(days)})
		}
		result, err := ApplyRetention(t.Context(), logr.Discard(), store, retentionTestPrefix, policy)
		require.NoError(t, err)
		require.Equal(t, &want, result)
		require.Equal(t, []string{retentionTestPrefix}, store.prefixes)
		require.Equal(t, 1, store.batches)
		expected := make([]string, len(deleteDays))
		for i, days := range deleteDays {
			expected[i] = key(days)
		}
		require.Equal(t, expected, store.attempted)
	})
}

func TestRetentionPolicy_MaxCount(t *testing.T) {
	checkRetentionPolicy(t, RetentionPolicy{MaxCount: 5},
		RetentionResult{TotalBackups: 15, DeletedByCount: 10}, 6, 7, 31, 32, 33, 34, 35, 36, 37, 38)
}

func TestRetentionPolicy_MaxAge(t *testing.T) {
	checkRetentionPolicy(t, RetentionPolicy{MaxAge: 168 * time.Hour},
		RetentionResult{TotalBackups: 15, DeletedByAge: 8}, 31, 32, 33, 34, 35, 36, 37, 38)
}

func TestRetentionPolicy_Combined(t *testing.T) {
	checkRetentionPolicy(t, RetentionPolicy{MaxCount: 10, MaxAge: 720 * time.Hour},
		RetentionResult{TotalBackups: 15, DeletedByCount: 5, DeletedByAge: 3}, 31, 32, 33, 34, 35, 36, 37, 38)
}

func TestRetentionResult(t *testing.T) {
	policy := RetentionPolicy{MaxCount: 2, MaxAge: time.Hour}
	t.Run("list failure", func(t *testing.T) {
		unavailable := errors.New("list unavailable")
		store := &recordingRetentionStore{listErr: unavailable}
		result, err := ApplyRetention(t.Context(), logr.Discard(), store, retentionTestPrefix, policy)
		require.ErrorIs(t, errors.Unwrap(err), unavailable)
		require.Nil(t, result)
		require.Equal(t, []string{retentionTestPrefix}, store.prefixes)
		require.Zero(t, store.batches)
	})

	newest := retentionTestPrefix + "1999-01-03T03-00-00Z-aaaaaaaa.snap"
	byAge := retentionTestPrefix + "1999-01-02T03-00-00Z-bbbbbbbb.snap"
	byCount := retentionTestPrefix + "1999-01-01T03-00-00Z-cccccccc.snap"
	for _, tc := range []struct {
		name       string
		deleteErr  error
		count, age int
	}{
		{name: "both limits count once", count: 1, age: 1},
		{name: "partial batch confirms neither deletion", deleteErr: errors.New("partial batch")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &recordingRetentionStore{
				objects:   []blobstore.ObjectInfo{{Key: byCount}, {Key: newest}, {Key: byAge}},
				deleteErr: tc.deleteErr,
			}
			result, err := ApplyRetention(t.Context(), logr.Discard(), store, retentionTestPrefix, policy)
			require.NoError(t, err)
			require.Equal(t, 1, store.batches)
			require.Equal(t, []string{byAge, byCount}, store.attempted)
			require.Equal(t, 3, result.TotalBackups)
			require.Equal(t, tc.count, result.DeletedByCount)
			require.Equal(t, tc.age, result.DeletedByAge)
			if tc.deleteErr != nil {
				require.Len(t, result.Errors, 1)
				require.ErrorIs(t, errors.Unwrap(result.Errors[0]), tc.deleteErr)
			} else {
				require.Empty(t, result.Errors)
			}
		})
	}
}

func TestApplyRetention_NeverDeletesNewestOrProtectedBackup(t *testing.T) {
	now := time.Now().UTC()
	key := func(age time.Duration, id string) string {
		generated, err := GenerateBackupKey("backups", "default", "cluster", "", now.Add(-age))
		if err != nil {
			t.Fatalf("GenerateBackupKey() error = %v", err)
		}
		return generated[:len(generated)-len("00000000.snap")] + id + ".snap"
	}
	newest := key(48*time.Hour, "cccccccc")
	protected := key(72*time.Hour, "bbbbbbbb")
	oldest := key(96*time.Hour, "aaaaaaaa")

	tests := []struct {
		name        string
		policy      RetentionPolicy
		wantDeleted []string
	}{
		{
			name:        "every backup older than max age keeps the newest",
			policy:      RetentionPolicy{MaxAge: 24 * time.Hour},
			wantDeleted: []string{protected, oldest},
		},
		{
			name:        "protected key survives age and count",
			policy:      RetentionPolicy{MaxCount: 1, MaxAge: 24 * time.Hour, ProtectedKey: protected},
			wantDeleted: []string{oldest},
		},
		{
			name:        "protected key occupies its rank",
			policy:      RetentionPolicy{MaxCount: 2, ProtectedKey: protected},
			wantDeleted: []string{oldest},
		},
		{
			name:   "active restore test survives age and count",
			policy: RetentionPolicy{MaxCount: 1, MaxAge: 24 * time.Hour, ProtectedKey: protected, RestoreTestKey: oldest},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &recordingRetentionStore{objects: []blobstore.ObjectInfo{
				{Key: oldest}, {Key: newest}, {Key: protected},
			}}
			_, err := ApplyRetention(t.Context(), logr.Discard(), store, retentionTestPrefix, tt.policy)
			require.NoError(t, err)
			require.ElementsMatch(t, tt.wantDeleted, store.attempted)
			if len(tt.wantDeleted) == 0 {
				require.Zero(t, store.batches)
			} else {
				require.Equal(t, 1, store.batches)
			}
		})
	}
}

func TestApplyRetention_OnlyManagesScheduledBackups(t *testing.T) {
	prefix := GetBackupListPrefix("backups", "default", "cluster")
	scheduled := func(ts, id string) string { return prefix + ts + "-" + id + ".snap" }
	oldScheduled := scheduled("2025-01-01T03-00-00Z", "aaaaaaaa")
	newScheduled := scheduled("2025-01-03T03-00-00Z", "cccccccc")
	untouched := []string{
		prefix + "pre-upgrade-2024-12-01T03-00-00Z-dddddddd.snap",
		prefix + "post-promotion-2024-12-01T03-00-00Z-eeeeeeee.snap",
		prefix + "nested/2024-12-01T03-00-00Z-ffffffff.snap",
		prefix + "operator-notes.txt",
		prefix + "2025-02-29T03-00-00Z-11111111.snap",
	}

	objects := make([]blobstore.ObjectInfo, 0, 2+len(untouched))
	objects = append(objects, blobstore.ObjectInfo{Key: oldScheduled}, blobstore.ObjectInfo{Key: newScheduled})
	for _, key := range untouched {
		objects = append(objects, blobstore.ObjectInfo{Key: key, LastModified: time.Unix(0, 0)})
	}
	store := &recordingRetentionStore{objects: objects}

	result, err := ApplyRetention(t.Context(), logr.Discard(), store, prefix, RetentionPolicy{MaxCount: 1, MaxAge: time.Hour})
	require.NoError(t, err)
	require.Equal(t, []string{oldScheduled}, store.attempted)
	require.Equal(t, 2, result.TotalBackups)
	require.Equal(t, len(untouched), result.SkippedObjects)
}
