package pipeline

import (
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// keepStoredShardCount makes a resume of m's upload keep the shard count the
// upload started with (#1439). Its stored chunks and the shard entries of its
// partial manifest are laid out for that count, and a resume that chose again
// (automatically, or from --shard-count, on a host with more cores) wrote its
// new chunks to shards the manifest doesn't have, so verify failed with
// "invalid shard ID". A manifest that records no shard count changes nothing.
func keepStoredShardCount(config *PipelineConfig, m *manifest.Manifest) {
	if m == nil || m.ShardCount <= 0 || config.ShardCount == m.ShardCount {
		return
	}
	if !config.Quiet {
		termsafe.Printf("📦 Upload %s keeps the %d shards it started with (this run would have used %d)\n",
			m.UploadID, m.ShardCount, config.ShardCount)
	}
	config.ShardCount = m.ShardCount
}
