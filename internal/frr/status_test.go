package frr

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeStatusTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("failed to write %s: %v", path, err)
	}
}

// redirectStatusFiles points the package status paths at a temp dir for the
// duration of the test.
func redirectStatusFiles(t *testing.T) (statusFile, runningConfigFile, lastErrorFile string) {
	t.Helper()
	dir := t.TempDir()
	statusFile = filepath.Join(dir, ".status")
	runningConfigFile = filepath.Join(dir, "running-config")
	lastErrorFile = filepath.Join(dir, "last-error")

	oldStatus, oldRunning, oldLastError := statusFileName, runningConfig, lastAppliedResult
	statusFileName, runningConfig, lastAppliedResult = statusFile, runningConfigFile, lastErrorFile
	t.Cleanup(func() {
		statusFileName, runningConfig, lastAppliedResult = oldStatus, oldRunning, oldLastError
	})
	return statusFile, runningConfigFile, lastErrorFile
}

// TestPollStatusUnchangedTimestampSuppressesRetry reproduces the A-059
// stale-success window: when the reloader dies mid-apply, .status keeps the
// previous timestamp, so polling neither publishes the new state nor asks
// the debouncer to retry, even if the surrounding files changed.
func TestPollStatusUnchangedTimestampSuppressesRetry(t *testing.T) {
	statusFile, runningConfigFile, lastErrorFile := redirectStatusFiles(t)
	writeStatusTestFile(t, statusFile, "100 success")
	writeStatusTestFile(t, runningConfigFile, "stale-running-config")
	writeStatusTestFile(t, lastErrorFile, "")

	reload := make(chan reloadEvent, 1)
	callbacks := 0
	f := &FRR{
		reloadConfig: reload,
		Status: Status{
			updateTime:       "100",
			Current:          "stale-running-config",
			LastReloadResult: ReloadSuccess,
		},
		onStatusChanged: func() { callbacks++ },
	}

	// Files a dead apply can leave behind change, but the status timestamp
	// does not, so the previous success stays authoritative.
	writeStatusTestFile(t, runningConfigFile, "new-running-config")
	writeStatusTestFile(t, lastErrorFile, "apply died")
	f.pollStatusOnce()

	select {
	case event := <-reload:
		t.Fatalf("unexpected reload retry for unchanged status timestamp: %+v", event)
	default:
	}
	if callbacks != 0 {
		t.Fatalf("expected no status callback, got %d", callbacks)
	}
	if f.Status.updateTime != "100" || f.Status.Current != "stale-running-config" ||
		f.Status.LastReloadResult != ReloadSuccess {
		t.Fatalf("stale success was not preserved: %+v", f.Status)
	}
}

// TestPollStatusChangedFailureRetries verifies that a completed failed
// reload is published and retried, which is the path the stock wrapper
// takes when only the Python apply child dies.
func TestPollStatusChangedFailureRetries(t *testing.T) {
	statusFile, runningConfigFile, lastErrorFile := redirectStatusFiles(t)
	writeStatusTestFile(t, statusFile, "200 failure")
	writeStatusTestFile(t, runningConfigFile, "new-running-config")
	writeStatusTestFile(t, lastErrorFile, "apply failed")

	reload := make(chan reloadEvent, 1)
	callbacks := 0
	f := &FRR{
		reloadConfig:    reload,
		Status:          Status{updateTime: "100", LastReloadResult: ReloadSuccess},
		onStatusChanged: func() { callbacks++ },
	}
	f.pollStatusOnce()

	select {
	case event := <-reload:
		if !event.useOld {
			t.Fatalf("expected retry with the last config, got %+v", event)
		}
	case <-time.After(time.Second):
		t.Fatal("expected a reload retry for a changed failure status")
	}
	if callbacks != 1 {
		t.Fatalf("expected one status callback, got %d", callbacks)
	}
	if f.Status.updateTime != "200" || f.Status.LastReloadResult == ReloadSuccess {
		t.Fatalf("failure status was not published: %+v", f.Status)
	}
}

// TestPollStatusChangedSuccessPublishes verifies a completed successful
// reload updates status without requesting a retry.
func TestPollStatusChangedSuccessPublishes(t *testing.T) {
	statusFile, runningConfigFile, lastErrorFile := redirectStatusFiles(t)
	writeStatusTestFile(t, statusFile, "300 success rev-1")
	writeStatusTestFile(t, runningConfigFile, "new-running-config")
	writeStatusTestFile(t, lastErrorFile, "")

	reload := make(chan reloadEvent, 1)
	callbacks := 0
	f := &FRR{
		reloadConfig:    reload,
		Status:          Status{updateTime: "200", LastReloadResult: ReloadSuccess},
		onStatusChanged: func() { callbacks++ },
	}
	f.pollStatusOnce()

	select {
	case event := <-reload:
		t.Fatalf("unexpected reload retry for success status: %+v", event)
	default:
	}
	if callbacks != 1 {
		t.Fatalf("expected one status callback, got %d", callbacks)
	}
	if f.Status.updateTime != "300" || f.Status.LastReloadRevision != "rev-1" ||
		f.Status.Current != "new-running-config" || f.Status.LastReloadResult != ReloadSuccess {
		t.Fatalf("success status was not published: %+v", f.Status)
	}
}

// TestPollStatusSameTimestampDifferentRevisionIgnored verifies that the
// timestamp, not the revision, is the completion identity. A revision-only
// change must not publish a new status or trigger a retry.
func TestPollStatusSameTimestampDifferentRevisionIgnored(t *testing.T) {
	statusFile, runningConfigFile, lastErrorFile := redirectStatusFiles(t)
	writeStatusTestFile(t, statusFile, "100 success rev-2")
	writeStatusTestFile(t, runningConfigFile, "new-running-config")
	writeStatusTestFile(t, lastErrorFile, "")

	reload := make(chan reloadEvent, 1)
	callbacks := 0
	f := &FRR{
		reloadConfig: reload,
		Status: Status{
			updateTime:         "100",
			Current:            "old-running-config",
			LastReloadResult:   ReloadSuccess,
			LastReloadRevision: "rev-1",
		},
		onStatusChanged: func() { callbacks++ },
	}
	f.pollStatusOnce()

	select {
	case event := <-reload:
		t.Fatalf("unexpected reload retry for revision-only change: %+v", event)
	default:
	}
	if callbacks != 0 {
		t.Fatalf("expected no status callback, got %d", callbacks)
	}
	if f.Status.updateTime != "100" || f.Status.LastReloadRevision != "rev-1" ||
		f.Status.Current != "old-running-config" || f.Status.LastReloadResult != ReloadSuccess {
		t.Fatalf("revision-only change altered published status: %+v", f.Status)
	}
}

// TestPollStatusMalformedStatusLeavesPriorState verifies that a torn or
// invalid status cannot create an acknowledgement and leaves the prior
// published state untouched.
func TestPollStatusMalformedStatusLeavesPriorState(t *testing.T) {
	statusFile, runningConfigFile, lastErrorFile := redirectStatusFiles(t)
	writeStatusTestFile(t, statusFile, "100 success rev-1 extra")
	writeStatusTestFile(t, runningConfigFile, "new-running-config")
	writeStatusTestFile(t, lastErrorFile, "")

	reload := make(chan reloadEvent, 1)
	callbacks := 0
	f := &FRR{
		reloadConfig: reload,
		Status: Status{
			updateTime:         "90",
			Current:            "old-running-config",
			LastReloadResult:   ReloadSuccess,
			LastReloadRevision: "rev-0",
		},
		onStatusChanged: func() { callbacks++ },
	}
	f.pollStatusOnce()

	select {
	case event := <-reload:
		t.Fatalf("unexpected reload retry for malformed status: %+v", event)
	default:
	}
	if callbacks != 0 {
		t.Fatalf("expected no status callback, got %d", callbacks)
	}
	if f.Status.updateTime != "90" || f.Status.LastReloadRevision != "rev-0" ||
		f.Status.Current != "old-running-config" || f.Status.LastReloadResult != ReloadSuccess {
		t.Fatalf("malformed status altered published state: %+v", f.Status)
	}
}
