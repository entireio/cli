package redact

import (
	"flag"
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	// Benchmarks keep the shipped shard size.
	flag.Parse()
	if !benchmarking() {
		jsonlShardTargetBytes = 16 << 10
	}
	os.Exit(m.Run())
}

// Reports whether -test.bench was set.
func benchmarking() bool {
	f := flag.Lookup("test.bench")
	return f != nil && f.Value.String() != ""
}

// The default, captured before TestMain runs.
var shippedShardTargetBytes = jsonlShardTargetBytes

// Pins the shipped shard size.
func TestJSONLShardTargetBytes_ProductionDefault(t *testing.T) {
	t.Parallel()
	if shippedShardTargetBytes != 1<<20 {
		t.Fatalf("production shard target = %d, want 1MiB", shippedShardTargetBytes)
	}
}
