package types

import (
	"database/sql"
	"encoding/json"
	"errors"
)

// Job status types.
const (
	JobQueued      = "queued"
	JobDownloading = "downloading"
	JobProbing     = "probing"
	JobEncoding    = "encoding"
	JobUploading   = "uploading"
	JobCompleted   = "completed"
	JobError       = "error"
	JobCancelled   = "cancelled"
	JobRestarting  = "restarting"
)

// JobStatuses All job status types.
var JobStatuses = []string{
	JobQueued,
	JobDownloading,
	JobProbing,
	JobEncoding,
	JobUploading,
	JobCompleted,
	JobError,
	JobCancelled,
	JobRestarting,
}

// IsTerminalStatus reports whether a status is final. A terminal status can
// not be moved by progress reports, by a stale execution, or by a manual
// status update.
func IsTerminalStatus(status string) bool {
	switch status {
	case JobCompleted, JobError, JobCancelled:
		return true
	}
	return false
}

// IsRunningStatus reports whether a status represents an active worker
// execution (as opposed to queued or a terminal state).
func IsRunningStatus(status string) bool {
	switch status {
	case JobDownloading, JobProbing, JobEncoding, JobUploading:
		return true
	}
	return false
}

// IsValidStatus reports whether a string is a known job status.
func IsValidStatus(status string) bool {
	for _, s := range JobStatuses {
		if s == status {
			return true
		}
	}
	return false
}

// allowedTransitions is the lifecycle state machine used by the job update
// endpoint. The worker uses the same model implicitly: it only moves forward
// one stage at a time. Running states are deliberately not allowed to jump
// straight to completed; only the final upload stage (driven by the worker)
// finishes a job as completed.
var allowedTransitions = map[string][]string{
	JobQueued:      {JobDownloading, JobCancelled, JobError},
	JobDownloading: {JobProbing, JobCancelled, JobError},
	JobProbing:     {JobEncoding, JobCancelled, JobError},
	JobEncoding:    {JobUploading, JobCancelled, JobError},
	JobUploading:   {JobCancelled, JobError},
	JobRestarting:  {JobQueued, JobDownloading, JobCancelled, JobError},
	JobCompleted:   {},
	JobCancelled:   {},
	JobError:       {},
}

// CanTransition reports whether a job may move from one status to another
// through the update endpoint. A no-op transition (same status) is accepted.
func CanTransition(from, to string) bool {
	if from == to {
		return true
	}
	for _, s := range allowedTransitions[from] {
		if s == to {
			return true
		}
	}
	return false
}

// CanRestart reports whether a job in the given status may be restarted. Only
// jobs that have stopped (error, cancelled, completed) can be restarted;
// queued or running jobs would otherwise spawn a second execution.
func CanRestart(status string) bool {
	switch status {
	case JobError, JobCancelled, JobCompleted, JobRestarting:
		return true
	}
	return false
}

// Errors returned by the job lifecycle.
var (
	// ErrCancelled is returned when an execution notices that the job was
	// cancelled and stops the current stage.
	ErrCancelled = errors.New(JobCancelled)

	// ErrStaleRun is returned when a guarded write is rejected because the job
	// is no longer owned by the calling execution (it was cancelled, finished
	// or restarted with a new run id).
	ErrStaleRun = errors.New("job run is stale")

	// ErrInvalidTransition is returned when a status update is not a legal
	// lifecycle transition.
	ErrInvalidTransition = errors.New("invalid job status transition")
)

// Job describes the job info.
type Job struct {
	ID          int64  `db:"id" json:"id"`
	GUID        string `db:"guid" json:"guid"`
	Preset      string `db:"preset" json:"preset"`
	CreatedDate string `db:"created_date" json:"created_date"`
	Status      string `db:"status" json:"status"`
	Source      string `db:"source" json:"source"`
	Destination string `db:"destination" json:"destination"`

	// RunID identifies the execution that currently owns this job. It is
	// cleared whenever a job is restarted so that late writes from a previous
	// execution can be rejected by the database.
	RunID           NullString `db:"run_id" json:"-"`
	CancelRequested bool       `db:"cancel_requested" json:"-"`

	// EncodeData.
	Encode `db:"encode"`

	LocalSource      string `json:"local_source,omitempty"`
	LocalDestination string `json:"local_destination,omitempty"`
	Streaming        bool   `json:"streaming"`
}

// JobRunState is the minimal view of a job execution used to detect
// cancellation, terminal states and superseded executions.
type JobRunState struct {
	GUID            string     `db:"guid" json:"guid"`
	Status          string     `db:"status" json:"status"`
	RunID           NullString `db:"run_id" json:"run_id"`
	CancelRequested bool       `db:"cancel_requested" json:"cancel_requested"`
}

// Encode describes the encode data.
type Encode struct {
	EncodeID int64       `db:"id" json:"-"`
	JobID    int64       `db:"job_id" json:"-"`
	Probe    NullString  `db:"probe" json:"probe,omitempty"`
	Options  NullString  `db:"options" json:"options,omitempty"`
	Progress NullFloat64 `db:"progress" json:"progress,omitempty"`
	Speed    NullString  `db:"speed" json:"speed"`
	FPS      NullFloat64 `db:"fps" json:"fps"`
}

// NullString is an alias for sql.NullString data type
type NullString struct {
	sql.NullString
}

// MarshalJSON for NullString
func (ns *NullString) MarshalJSON() ([]byte, error) {
	if !ns.Valid {
		return []byte("null"), nil
	}
	return json.Marshal(ns.String)
}

// NullInt64 is an alias for sql.NullInt64 data type
type NullInt64 struct {
	sql.NullInt64
}

// MarshalJSON for NullInt64
func (ni *NullInt64) MarshalJSON() ([]byte, error) {
	if !ni.Valid {
		return []byte("null"), nil
	}
	return json.Marshal(ni.Int64)
}

// NullFloat64 is an alias for sql.NullFloat64 data type
type NullFloat64 struct {
	sql.NullFloat64
}

// MarshalJSON for NullFloat64
func (nf *NullFloat64) MarshalJSON() ([]byte, error) {
	if !nf.Valid {
		return []byte("null"), nil
	}
	return json.Marshal(nf.Float64)
}
