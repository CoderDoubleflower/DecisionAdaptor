package keyring

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CoderDoubleflower/DecisionAdaptor/internal/bridge"
)

func openTestManager(t *testing.T, options Options) *Manager {
	t.Helper()
	if options.Path != "" {
		if err := os.MkdirAll(filepath.Dir(options.Path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Dir(options.Path), 0700); err != nil {
			t.Fatal(err)
		}
	}
	manager, err := Open(options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	return manager
}

func boolPointer(value bool) *bool { return &value }

func TestPersistentCRUDAndAuthoritativeEmptyState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "state.json")
	m := openTestManager(t, Options{Path: path, InitialKeys: []string{"initial-private-key"}})
	if got := m.Snapshot(); len(got.Keys) != 1 || got.Keys[0].ID != "key_1" || got.Keys[0].Name != "Key 1" || !got.Persistence.Healthy {
		t.Fatal("initial keys were not imported")
	}
	second, err := m.Add("备用账号", "second-private-key")
	if err != nil || second.ID != "key_2" {
		t.Fatalf("add failed: %v", err)
	}
	name := "主要账号"
	if _, err := m.Update("key_2", &name, boolPointer(false)); err != nil {
		t.Fatal(err)
	}
	if err := m.Delete("key_1"); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m = openTestManager(t, Options{Path: path, InitialKeys: []string{"must-not-be-imported"}})
	snapshot := m.Snapshot()
	if len(snapshot.Keys) != 1 || snapshot.Keys[0].ID != "key_2" || snapshot.Keys[0].Name != name || snapshot.Keys[0].Enabled || snapshot.Keys[0].Status != "disabled" {
		t.Fatal("stored changes did not survive restart or deleted seeds returned")
	}
	if _, _, ok := m.Select(); ok {
		t.Fatal("persistently disabled key was selected")
	}
	third, err := m.Add("", "third-private-key")
	if err != nil || third.ID != "key_3" {
		t.Fatal("a deleted key ID was reused")
	}
	if err := m.Delete("key_2"); err != nil {
		t.Fatal(err)
	}
	if err := m.Delete("key_3"); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m = openTestManager(t, Options{Path: path, InitialKeys: []string{"initial-private-key"}})
	if len(m.Snapshot().Keys) != 0 {
		t.Fatal("an authoritative empty file was reseeded")
	}
	fourth, err := m.Add("", "new-private-key")
	if err != nil || fourth.ID != "key_4" {
		t.Fatal("empty-pool restart reset the ID counter")
	}
	for filename, want := range map[string]os.FileMode{path: 0600, path + ".lock": 0600, filepath.Dir(path): 0700} {
		info, err := os.Stat(filename)
		if err != nil || info.Mode().Perm() != want {
			t.Errorf("private state permissions are incorrect for %s", filepath.Base(filename))
		}
	}
}

func TestSecondWriterRejectedAndCloseReleasesLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	m := openTestManager(t, Options{Path: path})
	if other, err := Open(Options{Path: path}); other != nil || !errors.Is(err, ErrPersistence) {
		t.Fatal("second state writer was not rejected")
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal("Close is not idempotent")
	}
	_ = openTestManager(t, Options{Path: path})
}

func TestPersistenceFailureRollsBackEveryCRUDOperation(t *testing.T) {
	for _, operation := range []string{"add", "update", "delete"} {
		t.Run(operation, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.json")
			m := openTestManager(t, Options{Path: path, InitialKeys: []string{"rollback-private-key"}})
			before := m.Snapshot()
			if err := os.Rename(path, path+".backup"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(path, 0700); err != nil {
				t.Fatal(err)
			}
			var err error
			switch operation {
			case "add":
				_, err = m.Add("added", "additional-private-key")
			case "update":
				name := "changed"
				_, err = m.Update("key_1", &name, boolPointer(false))
			case "delete":
				err = m.Delete("key_1")
			}
			if !errors.Is(err, ErrPersistence) {
				t.Fatal("failed persistence was reported as successful")
			}
			after := m.Snapshot()
			if len(after.Keys) != 1 || after.Keys[0].Name != before.Keys[0].Name || !after.Keys[0].Enabled || after.ActiveKeyID != before.ActiveKeyID || !after.UpdatedAt.Equal(before.UpdatedAt) {
				t.Fatal("failed administrative change affected live state")
			}
			if after.Persistence.Healthy || after.Persistence.ErrorCode != "state_save_failed" {
				t.Fatal("save failure was hidden from the safe snapshot")
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(path+".backup", path); err != nil {
				t.Fatal(err)
			}
			added, err := m.Add("recovered", "recovered-private-key")
			if err != nil || added.ID != "key_2" || !m.Snapshot().Persistence.Healthy {
				t.Fatal("persistence recovery or transactional ID allocation failed")
			}
		})
	}
}

func TestAdministrativeRevisionAndRemovedLeases(t *testing.T) {
	m := openTestManager(t, Options{InitialKeys: []string{"first-lease-secret", "second-lease-secret"}})
	first, _, ok := m.Select()
	if !ok || first.Revision != 1 {
		t.Fatal("initial lease was not issued")
	}
	m.Observe(first, 401, "")
	if m.State(first.ID) != "auth_failed" {
		t.Fatal("401 was not reflected in runtime state")
	}
	if _, err := m.Update(first.ID, nil, boolPointer(true)); err != nil {
		t.Fatal(err)
	}
	m.Observe(first, 401, "")
	m.Observe(first, 429, "3600")
	if m.State(first.ID) != "ready" {
		t.Fatal("a stale lease overrode an administrator's re-enable")
	}
	reenabled, _, _ := m.Select()
	if reenabled.ID != first.ID || reenabled.Revision != 2 {
		t.Fatal("explicit re-enable did not advance the lease revision")
	}
	if _, err := m.Update(first.ID, nil, boolPointer(false)); err != nil {
		t.Fatal(err)
	}
	m.Observe(reenabled, 200, "")
	if m.State(first.ID) != "disabled" {
		t.Fatal("late success cleared administrative disable")
	}
	second, _, ok := m.Select()
	if !ok || second.ID != "key_2" {
		t.Fatal("disabled current key was reused")
	}
	if err := m.Delete(second.ID); err != nil {
		t.Fatal(err)
	}
	m.Observe(second, 401, "")
	if m.State(second.ID) != "removed" {
		t.Fatal("deleted key was recreated by an in-flight response")
	}
	third, err := m.Add("replacement", "second-lease-secret")
	if err != nil || third.ID != "key_3" || m.State(third.ID) != "ready" {
		t.Fatal("replacement reused a deleted ID or runtime state")
	}
}

func TestRuntimeFailuresResetAcrossRestartButDisabledPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	m := openTestManager(t, Options{Path: path, InitialKeys: []string{"restart-first-secret", "restart-second-secret", "restart-third-secret"}})
	first, _, _ := m.Select()
	m.Observe(first, 401, "")
	second, _, _ := m.Select()
	m.Observe(second, 403, "")
	if _, err := m.Update("key_3", nil, boolPointer(false)); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m = openTestManager(t, Options{Path: path})
	if m.State("key_1") != "ready" || m.State("key_2") != "ready" || m.State("key_3") != "disabled" {
		t.Fatal("restart did not distinguish runtime failure and administrative state")
	}
}

func TestValidationAndSafeErrors(t *testing.T) {
	m := openTestManager(t, Options{ForbiddenKeys: []string{"adapter-private-secret", "admin-private-secret"}})
	for _, key := range []string{"", "has space", "has\nnewline", "密钥", strings.Repeat("x", 4097), "adapter-private-secret", "admin-private-secret"} {
		if _, err := m.Add("name", key); !errors.Is(err, ErrInvalidKey) {
			t.Fatal("invalid or forbidden key was accepted")
		}
	}
	for _, name := range []string{" ", "name\ncontrol", string([]byte{0xff}), strings.Repeat("名", 81)} {
		if _, err := m.Add(name, "valid-private-secret"); !errors.Is(err, ErrInvalidName) {
			t.Fatal("invalid name was accepted")
		}
	}
	key, err := m.Add(strings.Repeat("名", 80), strings.Repeat("k", 4096))
	if err != nil || key.ID != "key_1" {
		t.Fatal("valid name/key boundaries were rejected")
	}
	if _, err := m.Add("duplicate", strings.Repeat("k", 4096)); !errors.Is(err, ErrDuplicate) {
		t.Fatal("duplicate key was accepted")
	}
	if _, err := m.Update("missing", nil, nil); !errors.Is(err, ErrNotFound) {
		t.Fatal("missing key update did not return ErrNotFound")
	}
	if err := m.Delete("missing"); !errors.Is(err, ErrNotFound) {
		t.Fatal("missing key deletion did not return ErrNotFound")
	}
	for i := 1; i < MaxKeys; i++ {
		if _, err := m.Add("", fmt.Sprintf("bounded-private-key-%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.Add("", "over-limit-private-key"); !errors.Is(err, ErrLimit) {
		t.Fatal("key count limit was not enforced")
	}
}

func TestStatisticsBatchSaveAndSnapshotIsolation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	now := time.Date(2026, 12, 9, 12, 30, 0, 0, time.UTC)
	m := openTestManager(t, Options{Path: path, InitialKeys: []string{"stats-private-secret"}, Now: func() time.Time { return now }})
	m.Record(Call{RequestID: "request-1", At: now, KeyID: "key_1", Model: "gpt-6-luna", StatusCode: 200, UpstreamStatusCode: 200, DurationMS: 100, InputTokens: 40, OutputTokens: 3})
	m.Record(Call{RequestID: "request-2", At: now.Add(-time.Minute), KeyID: "key_1", StatusCode: 502, DurationMS: 50})
	snapshot := m.Snapshot()
	if snapshot.Totals.Requests != 2 || snapshot.Totals.Successes != 1 || snapshot.Totals.Failures != 1 || snapshot.Totals.InputTokens != 40 || snapshot.Totals.OutputTokens != 3 || snapshot.Totals.TotalDurationMS != 150 || snapshot.Keys[0].Stats.Requests != 2 || len(snapshot.Recent) != 2 || snapshot.Recent[0].RequestID != "request-1" || len(snapshot.Buckets) != 1 || snapshot.Buckets[0].Requests != 2 {
		t.Fatal("statistics were not aggregated or sorted correctly")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var beforeFlush diskState
	if err := json.Unmarshal(data, &beforeFlush); err != nil || beforeFlush.Totals.Requests != 0 {
		t.Fatal("Record performed an unwanted synchronous disk write")
	}
	snapshot.Keys[0].Name = "changed locally"
	snapshot.Recent[0].RequestID = "changed locally"
	*snapshot.Totals.LastUsedAt = time.Time{}
	*snapshot.Keys[0].Stats.LastUsedAt = time.Time{}
	*snapshot.Buckets[0].LastUsedAt = time.Time{}
	*snapshot.Persistence.LastSavedAt = time.Time{}
	if fresh := m.Snapshot(); fresh.Keys[0].Name != "Key 1" || fresh.Recent[0].RequestID != "request-1" || fresh.Totals.LastUsedAt.IsZero() || fresh.Keys[0].Stats.LastUsedAt.IsZero() || fresh.Buckets[0].LastUsedAt.IsZero() || fresh.Persistence.LastSavedAt.IsZero() {
		t.Fatal("snapshot aliases live state")
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m = openTestManager(t, Options{Path: path, Now: func() time.Time { return now }})
	if m.Snapshot().Totals.Requests != 2 || len(m.Snapshot().Recent) != 2 {
		t.Fatal("Close did not persist batched statistics")
	}
}

func TestRetentionLimitsAndCounterSaturation(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 30, 0, 0, time.UTC)
	m := openTestManager(t, Options{InitialKeys: []string{"retention-private-secret"}, Now: func() time.Time { return now }})
	for i := 0; i < 600; i++ {
		m.Record(Call{RequestID: fmt.Sprintf("request-%d", i), At: now.Add(-time.Duration(i) * time.Minute), KeyID: "key_1", StatusCode: 200})
	}
	if got := m.Snapshot(); len(got.Recent) != 500 || got.Recent[0].RequestID != "request-0" || got.Totals.Requests != 600 {
		t.Fatal("recent-call cap altered cumulative totals or ordering")
	}
	for i := 0; i < 170; i++ {
		m.Record(Call{At: now.Add(-time.Duration(i) * time.Hour), StatusCode: 502})
	}
	if got := m.Snapshot(); len(got.Buckets) != 168 || got.Totals.Requests != 770 {
		t.Fatal("hourly bucket cap or cumulative total is incorrect")
	}
	m.Record(Call{At: now, StatusCode: 200, InputTokens: math.MaxInt64, OutputTokens: -7, DurationMS: math.MaxInt64})
	m.Record(Call{At: now, StatusCode: 200, InputTokens: 1, DurationMS: 1})
	if got := m.Snapshot(); got.Totals.InputTokens != math.MaxInt64 || got.Totals.TotalDurationMS != math.MaxInt64 || got.Totals.OutputTokens != 0 {
		t.Fatal("statistics overflowed or included negative values")
	}
	now = now.Add(7*24*time.Hour + time.Nanosecond)
	if got := m.Snapshot(); len(got.Recent) != 0 || len(got.Buckets) != 0 || got.Totals.Requests != 772 {
		t.Fatal("expired details survived retention or cumulative totals were erased")
	}
}

func TestSnapshotAndMetadataNeverExposeCredentials(t *testing.T) {
	upstream, adapter, admin := "upstream-private-secret", "adapter-private-secret", "admin-private-secret"
	m := openTestManager(t, Options{InitialKeys: []string{upstream}, ForbiddenKeys: []string{adapter, admin}})
	m.Record(Call{RequestID: "request-" + upstream, UpstreamRequestID: "req-" + adapter, Model: admin, ErrorCode: adapter, KeyID: upstream, StatusCode: 502})
	for _, private := range []string{upstream, adapter, admin} {
		if got := m.SanitizeRequestID("req-" + private); got != "" {
			t.Fatal("request ID exposed a configured credential")
		}
	}
	if m.SanitizeRequestID("req-extra-private-secret", "extra-private-secret") != "" || m.SanitizeRequestID("req-valid_123.4") != "req-valid_123.4" {
		t.Fatal("request ID whitelist or extra-secret filtering failed")
	}
	if err := m.Delete("key_1"); err != nil {
		t.Fatal(err)
	}
	if m.SanitizeRequestID("req-"+upstream) != "" {
		t.Fatal("an in-flight deleted key could leak through request metadata")
	}
	m.Record(Call{RequestID: "prior-metadata", UpstreamRequestID: "req-future-private-key", Model: "future-private-key", StatusCode: 200})
	if _, err := m.Add("new key", "future-private-key"); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(m.Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{upstream, adapter, admin, "future-private-key"} {
		if strings.Contains(string(data), private) {
			t.Fatal("snapshot exposed a credential through public metadata")
		}
	}
	lease, _, _ := m.Select()
	data, err = json.Marshal(lease)
	if err != nil || string(data) != "{}" {
		t.Fatal("lease can accidentally be serialized with credentials")
	}
}

func TestDiagnosticMetadataIsPrivateAndSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "state.json")
	opts := Options{Path: path, InitialKeys: []string{"test-persistent-key"}}
	m := openTestManager(t, opts)
	items := []bridge.AnswerDiagnostic{
		{Category: "hate/threatening", Source: "type", FieldType: "absent", FieldEmpty: true, Refused: true},
		{Category: "CUSTOM-PRIVATE-NAME", Source: "field", FieldType: "boolean", Refused: true},
		{Category: "hate", Source: "UNTRUSTED-SOURCE", FieldType: "string"},
		{Category: "hate", Source: "field", FieldType: "UNTRUSTED-TYPE"},
	}
	m.Record(Call{RequestID: "req-one", UpstreamRequestID: "req_provider", KeyID: "key_1",
		StatusCode: 400, UpstreamStatusCode: 200, ErrorCode: "upstream_refusal",
		QuestionCount: 13, AnsweredCount: 11, RefusalCount: 2, Diagnostics: items,
		UsageStatus: "reported", InputTokens: 30, OutputTokens: 1, CachedTokens: 20})
	// Neither the producer nor a reader owns the manager's copy.
	items[0].Category = "producer-alias"
	snap := m.Snapshot()
	if len(snap.Recent) != 1 || len(snap.Recent[0].Diagnostics) != 2 {
		t.Fatal("diagnostic metadata was not sanitized")
	}
	snap.Recent[0].Diagnostics[0].Category = "reader-alias"
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"CUSTOM-PRIVATE-NAME", "UNTRUSTED-", "producer-alias", "reader-alias"} {
		if strings.Contains(string(data), forbidden) {
			t.Fatal("private or aliased diagnostic on disk")
		}
	}
	fresh := openTestManager(t, opts).Snapshot()
	if len(fresh.Recent) != 1 || fresh.Totals.Failures != 1 || fresh.Totals.InputTokens != 30 || fresh.Keys[0].Stats.OutputTokens != 1 {
		t.Fatal("failed-call statistics did not survive restart")
	}
	rec := fresh.Recent[0]
	if rec.UpstreamRequestID != "req_provider" || rec.AnsweredCount != 11 || rec.RefusalCount != 2 ||
		rec.UsageStatus != "reported" || rec.CachedTokens != 20 || len(rec.Diagnostics) != 2 ||
		rec.Diagnostics[0].Category != "hate/threatening" || rec.Diagnostics[1].Category != "custom" {
		t.Fatalf("unexpected persisted diagnostics: %+v", rec)
	}
}

func TestStatisticsFlushFailureDoesNotBlockMemoryUpdates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	m := openTestManager(t, Options{Path: path})
	if err := os.Rename(path, path+".backup"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	m.Record(Call{StatusCode: 200})
	m.mu.Lock()
	err := m.persistLocked(m.diskStateLocked())
	m.mu.Unlock()
	if !errors.Is(err, ErrPersistence) {
		t.Fatal("expected injected persistence failure")
	}
	m.Record(Call{StatusCode: 502})
	if got := m.Snapshot(); got.Totals.Requests != 2 || got.Persistence.Healthy || got.Persistence.ErrorCode != "state_save_failed" {
		t.Fatal("statistics stopped updating or failure was not visible")
	}
	if err := m.Close(); !errors.Is(err, ErrPersistence) {
		t.Fatal("final flush failure was hidden")
	}
	if err := m.Close(); !errors.Is(err, ErrPersistence) {
		t.Fatal("Close did not preserve its first result")
	}
}

func TestPeriodicStatisticsFlush(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	m := openTestManager(t, Options{Path: path})
	m.Record(Call{StatusCode: 200})
	deadline := time.NewTimer(7 * time.Second)
	defer deadline.Stop()
	poll := time.NewTicker(50 * time.Millisecond)
	defer poll.Stop()
	for {
		select {
		case <-deadline.C:
			t.Fatal("periodic statistics flush did not save pending records")
		case <-poll.C:
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var state diskState
			if err := json.Unmarshal(data, &state); err != nil {
				t.Fatal("periodic write exposed incomplete JSON")
			}
			if state.Totals.Requests == 1 {
				return
			}
		}
	}
}

func TestConcurrentSelectionAdministrationAndStatistics(t *testing.T) {
	m := openTestManager(t, Options{InitialKeys: []string{"concurrent-first-secret", "concurrent-second-secret"}})
	var workers sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		workers.Go(func() {
			for i := 0; i < 100; i++ {
				lease, _, _ := m.Select()
				m.Observe(lease, 200, "")
				m.Record(Call{RequestID: "concurrent-request", KeyID: lease.ID, StatusCode: 200, InputTokens: 1})
				_ = m.Snapshot()
				_ = m.SanitizeRequestID("req-concurrent")
			}
		})
	}
	workers.Go(func() {
		for i := 0; i < 100; i++ {
			_, _ = m.Update("key_1", nil, boolPointer(i%2 == 0))
			key, err := m.Add("temporary", fmt.Sprintf("temporary-private-secret-%d", i))
			if err == nil {
				_ = m.Delete(key.ID)
			}
		}
	})
	workers.Wait()
	if got := m.Snapshot(); got.Totals.Requests != 800 || got.Totals.InputTokens != 800 || len(got.Recent) != 500 {
		t.Fatal("concurrent updates lost statistics")
	}
}

func TestPostRenameDurabilityFailureKeepsMemoryAndFileConsistent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	m := openTestManager(t, Options{Path: path, InitialKeys: []string{"original-private-key"}})
	before := m.Snapshot()
	m.mu.Lock()
	m.writeFile = func(path string, data []byte) (bool, error) {
		committed, err := atomicWrite(path, data)
		if err != nil {
			return committed, err
		}
		return true, errors.New("simulated directory sync failure after rename")
	}
	m.mu.Unlock()
	added, err := m.Add("committed", "committed-private-key")
	if err != nil || added.ID != "key_2" {
		t.Fatal("a completed rename was incorrectly represented as a rollback")
	}
	after := m.Snapshot()
	if len(after.Keys) != 2 || after.Persistence.Healthy || after.Persistence.ErrorCode != "state_durability_uncertain" || !after.Persistence.LastSavedAt.Equal(*before.Persistence.LastSavedAt) {
		t.Fatal("committed-but-unconfirmed durability state was not reported accurately")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var state diskState
	if err := json.Unmarshal(data, &state); err != nil || len(state.Keys) != len(after.Keys) || state.Keys[1].ID != added.ID {
		t.Fatal("memory and the renamed state file disagree")
	}
	m.mu.Lock()
	m.writeFile = atomicWrite
	m.mu.Unlock()
	if err := m.Close(); err != nil || !m.Snapshot().Persistence.Healthy {
		t.Fatal("a later durable flush did not recover persistence health")
	}
}

func TestDeletedSecretHistoryIsBoundedAndLeaseExtrasRemainProtected(t *testing.T) {
	m := openTestManager(t, Options{InitialKeys: []string{"current-private-key"}, ForbiddenKeys: []string{"administrator-private-key"}})
	for i := 0; i < retiredSecretLimit+20; i++ {
		added, err := m.Add("rotated", fmt.Sprintf("retired-private-key-%d", i))
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Delete(added.ID); err != nil {
			t.Fatal(err)
		}
	}
	if len(m.retired) != retiredSecretLimit || len(m.knownSecret) > retiredSecretLimit+2 {
		t.Fatal("repeated add/delete operations grew secret history without a bound")
	}
	if m.SanitizeRequestID("req-current-private-key") != "" || m.SanitizeRequestID("req-administrator-private-key") != "" || m.SanitizeRequestID("req-retired-private-key-0", "retired-private-key-0") != "" {
		t.Fatal("history bounding lost protection for a live or in-flight credential")
	}
}

func TestUnsafeParentPermissionsAreNotSilentlyChanged(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "shared")
	if err := os.Mkdir(directory, 0755); err != nil {
		t.Fatal(err)
	}
	if manager, err := Open(Options{Path: filepath.Join(directory, "state.json")}); manager != nil || !errors.Is(err, ErrPersistence) {
		t.Fatal("non-private storage directory was accepted")
	}
	info, err := os.Stat(directory)
	if err != nil || info.Mode().Perm() != 0755 {
		t.Fatal("opening state unexpectedly changed a shared directory's permissions")
	}
}

func TestCorruptStateNeverReimportsEnvironmentKeys(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "private")
	if err := os.Mkdir(directory, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "state.json")
	for _, data := range []string{"", `null`, `{"private":"must-not-appear-in-error"}`, `{"version":1}garbage`} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		manager, err := Open(Options{Path: path, InitialKeys: []string{"must-not-be-reimported"}})
		if manager != nil || !errors.Is(err, ErrPersistence) || strings.Contains(err.Error(), "must-not") {
			t.Fatal("corrupt state was replaced by seed keys or exposed private details")
		}
	}
}
