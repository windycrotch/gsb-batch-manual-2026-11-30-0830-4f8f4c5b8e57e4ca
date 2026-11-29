package types

import "testing"

func TestIsTerminalStatus(t *testing.T) {
	terminal := []string{JobCompleted, JobError, JobCancelled}
	for _, s := range terminal {
		if !IsTerminalStatus(s) {
			t.Errorf("%q should be terminal", s)
		}
	}

	active := []string{JobQueued, JobDownloading, JobProbing, JobEncoding, JobUploading, JobRestarting}
	for _, s := range active {
		if IsTerminalStatus(s) {
			t.Errorf("%q should not be terminal", s)
		}
	}
}

func TestIsRunningStatus(t *testing.T) {
	running := []string{JobDownloading, JobProbing, JobEncoding, JobUploading}
	for _, s := range running {
		if !IsRunningStatus(s) {
			t.Errorf("%q should be running", s)
		}
	}

	notRunning := []string{JobQueued, JobCompleted, JobError, JobCancelled, JobRestarting}
	for _, s := range notRunning {
		if IsRunningStatus(s) {
			t.Errorf("%q should not be running", s)
		}
	}
}

func TestCanRestart(t *testing.T) {
	restartable := []string{JobError, JobCancelled, JobCompleted, JobRestarting}
	for _, s := range restartable {
		if !CanRestart(s) {
			t.Errorf("%q should be restartable", s)
		}
	}

	blocked := []string{JobQueued, JobDownloading, JobProbing, JobEncoding, JobUploading}
	for _, s := range blocked {
		if CanRestart(s) {
			t.Errorf("%q must not be restartable", s)
		}
	}
}

func TestCanTransition(t *testing.T) {
	cases := []struct {
		from string
		to   string
		want bool
	}{
		{JobQueued, JobDownloading, true},
		{JobDownloading, JobProbing, true},
		{JobProbing, JobEncoding, true},
		{JobEncoding, JobUploading, true},
		{JobEncoding, JobError, true},
		{JobQueued, JobCancelled, true},

		// Running states must not jump straight to completed.
		{JobQueued, JobCompleted, false},
		{JobDownloading, JobCompleted, false},
		{JobProbing, JobCompleted, false},
		{JobEncoding, JobCompleted, false},
		{JobUploading, JobCompleted, false},

		// Backwards and terminal moves are illegal.
		{JobDownloading, JobQueued, false},
		{JobCancelled, JobCompleted, false},
		{JobCancelled, JobEncoding, false},
		{JobCompleted, JobEncoding, false},
		{JobError, JobEncoding, false},
	}

	for _, tc := range cases {
		if got := CanTransition(tc.from, tc.to); got != tc.want {
			t.Errorf("CanTransition(%q, %q) = %v, want %v", tc.from, tc.to, got, tc.want)
		}
	}
}

func TestCanTransitionNoOp(t *testing.T) {
	for _, s := range JobStatuses {
		if !CanTransition(s, s) {
			t.Errorf("CanTransition(%q, %q) should be true", s, s)
		}
	}
}

func TestIsValidStatus(t *testing.T) {
	if !IsValidStatus(JobEncoding) {
		t.Error("encoding should be a valid status")
	}
	if IsValidStatus("bogus") {
		t.Error("bogus should not be a valid status")
	}
}
