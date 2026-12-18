package coordination

import "testing"

// An empty mapping (no active workers observed this tick) owns no shards;
// AssignmentFor must return an empty slice rather than dividing ShardCount
// by zero when sizing its result.
func TestAssignmentFor_EmptyMapping_ReturnsNoShards(t *testing.T) {
	c := newCoordinator(nil, nil, Options{ClusterID: "c1", PodIP: "10.0.0.1"})
	// cache.mapping is left at its zero value: the state recompute() leaves
	// behind when ListActive returns an empty slice.
	shards, epoch := c.AssignmentFor("10.0.0.1")
	if len(shards) != 0 {
		t.Fatalf("shards = %v, want none for an empty mapping", shards)
	}
	if epoch != 0 {
		t.Fatalf("epoch = %d, want 0", epoch)
	}
}
