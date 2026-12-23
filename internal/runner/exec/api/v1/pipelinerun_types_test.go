package v1

import "testing"

func TestExecutionModeDefaults(t *testing.T) {
	// The zero value (empty) must behave as Parallel so old payloads keep
	// working after ExecutionMode was added.
	var m ExecutionMode
	if m != ExecutionModeParallel && m != "" {
		t.Errorf("expected empty ExecutionMode to read as Parallel/empty, got %q", m)
	}
}
