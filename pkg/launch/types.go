// Package launch provides autonomous archival for CargoShip deployed on a
// remote host such as a NAS.
//
// A ghost ship polls its configured watch paths on an interval, matches each
// file against archival rules, and uploads matches to S3 on its own. It accepts
// no inbound connections and requires nothing else to be running: the
// distributed controller this package once talked to was removed in #340, and
// the parallel agent implementation that duplicated GhostShip in #347.
package launch

import "time"

// WatchPath defines a directory a ghost ship monitors for archival candidates.
type WatchPath struct {
	Path            string        `json:"path" yaml:"path"`
	IncludePatterns []string      `json:"include_patterns" yaml:"include_patterns"`
	ExcludePatterns []string      `json:"exclude_patterns" yaml:"exclude_patterns"`
	MinAge          time.Duration `json:"min_age" yaml:"min_age"`
	StorageClass    string        `json:"storage_class" yaml:"storage_class"`
	Recursive       bool          `json:"recursive" yaml:"recursive"`

	// FollowRootSymlink lets `ghostship run` back up a watch path that is a
	// symbolic link to a directory (#1359). Without it such a path is refused
	// every cycle. With it the agent follows the link (the path itself only;
	// links inside the tree are still skipped), pins the directory it resolves
	// to on the first cycle, and refuses the path once the link points
	// anywhere else. Turning it on for an existing path widens scope.
	FollowRootSymlink bool `json:"follow_root_symlink,omitempty" yaml:"follow_root_symlink,omitempty"`

	// AllowEmptySource lets `ghostship run` back up a watch path that holds no
	// files (#1450). Without it such a cycle fails: an unmounted share and the
	// directory Docker creates for a missing bind-mount source are empty, and
	// with --track-deletes the cycle would record every file deleted.
	AllowEmptySource bool `json:"allow_empty_source,omitempty" yaml:"allow_empty_source,omitempty"`

	// MaxDeletePercent is the largest share (1-100) of the previous version's
	// files one cycle may record deleted before it is refused (#1450). 0
	// means the default, manifest.DefaultMaxDeletePercent; 100 turns the cap
	// off.
	MaxDeletePercent int `json:"max_delete_percent,omitempty" yaml:"max_delete_percent,omitempty"`

	// DropEncryption says the operator means to back this watch path up
	// with weaker encryption than its dataset has (#1641): no KMS key, or
	// plaintext manifests. Without it such a cycle is refused. With it the
	// cycle starts a new dataset with a full version, so plaintext never
	// extends the encrypted dataset, which stays as it was. It does nothing
	// once the dataset the path builds on is no longer encrypted.
	DropEncryption bool `json:"drop_encryption,omitempty" yaml:"drop_encryption,omitempty"`
}

// JobState represents the state of an archival job.
type JobState string

const (
	JobStatePending   JobState = "pending"
	JobStateRunning   JobState = "running"
	JobStateCompleted JobState = "completed"
	JobStateFailed    JobState = "failed"
	JobStateCancelled JobState = "cancelled"
)

// TestResults contains the results of a throughput test run.
//
// This and NetworkUtilization are consumed by cmd/cargoship-test, which builds
// them directly. They were declared alongside the astrapi launcher deleted in
// #347; only the types were ever reachable.
type TestResults struct {
	TestType              string              `json:"test_type"`
	Success               bool                `json:"success"`
	TotalFiles            int                 `json:"total_files"`
	ProcessedFiles        int                 `json:"processed_files"`
	TotalBytes            int64               `json:"total_bytes"`
	ProcessedBytes        int64               `json:"processed_bytes"`
	Duration              time.Duration       `json:"duration"`
	AverageThroughputMBps float64             `json:"average_throughput_mbps"`
	PeakThroughputMBps    float64             `json:"peak_throughput_mbps"`
	OptimizationStats     interface{}         `json:"optimization_stats,omitempty"`
	NetworkUtilization    *NetworkUtilization `json:"network_utilization,omitempty"`
	ErrorCount            int                 `json:"error_count"`
	Errors                []string            `json:"errors,omitempty"`
}

// NetworkUtilization provides detailed network performance metrics.
type NetworkUtilization struct {
	LocalNetworkMbps   float64 `json:"local_network_mbps"`  // local network (10Gbps)
	InternetMbps       float64 `json:"internet_mbps"`       // Internet to AWS (5Gbps)
	LocalEfficiency    float64 `json:"local_efficiency"`    // % of 10Gbps utilized
	InternetEfficiency float64 `json:"internet_efficiency"` // % of 5Gbps utilized
	OptimalPathUsed    bool    `json:"optimal_path_used"`   // whether the optimal path was used
}
