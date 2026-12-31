package model

import "time"

// Health check states. A state other than observed means that the counts are
// missing, not that they are zero.
const (
	HealthObserved    = "observed"
	HealthUnsupported = "unsupported"
	HealthUnknown     = "unknown"

	RestartMarkerPresent = "marker-present"
	RestartNoMarker      = "no-marker"
)

// Hints are possible explanations that Control cannot confirm. Everything else
// in MachineHealth is a direct reading.
const (
	HintTasksStuck   = "kernel-tasks-stuck-unconfirmed"
	HintTasksWaiting = "blocked-tasks-waiting-for-io-unconfirmed"
	HintLoadInflated = "load-from-blocked-tasks-unconfirmed"
	HintRestart      = "restart-needed-unconfirmed"
)

// MachineHealth is one on-demand reading of the machine. It contains no process
// names, IDs, paths or addresses.
type MachineHealth struct {
	CheckedAt      time.Time      `json:"checkedAt"`
	BlockedTasks   BlockedTasks   `json:"blockedTasks"`
	PendingRestart PendingRestart `json:"pendingRestart"`
	Hints          []string       `json:"hints"`
}

// BlockedTasks counts threads in uninterruptible sleep, kernel state D.
type BlockedTasks struct {
	State string `json:"state"`
	// Partial says why threads may be missing from the counts.
	Partial []string `json:"partial,omitempty"`
	Threads *int     `json:"threads,omitempty"`
	// Blocked is the number at the first look, where short waits are normal.
	Blocked *int `json:"blocked,omitempty"`
	// BlockedThroughout did not run at all for SampleMillis.
	BlockedThroughout *int  `json:"blockedThroughout,omitempty"`
	SampleMillis      int64 `json:"sampleMillis,omitempty"`
	// HungTaskDetections is the kernel's own count since boot. It counts a task
	// again at every check, and includes tasks that have recovered.
	HungTaskDetections *uint64  `json:"hungTaskDetections,omitempty"`
	Load1              *float64 `json:"load1,omitempty"`
}

// PendingRestart reports the marker that Debian and Ubuntu packages leave when
// they ask for a restart. The system clears it at boot.
type PendingRestart struct {
	State           string     `json:"state"`
	MarkedAt        *time.Time `json:"markedAt,omitempty"`
	Packages        []string   `json:"packages,omitempty"`
	OmittedPackages int        `json:"omittedPackages,omitempty"`
}
