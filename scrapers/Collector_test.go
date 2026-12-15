package scrapers

import (
	"testing"
	"time"
)

func TestFailoverRetryDelay(t *testing.T) {
	testCases := []struct {
		failures int
		expected time.Duration
	}{
		{1, failoverRetryDelayMin},
		{2, 2 * failoverRetryDelayMin},
		{3, 4 * failoverRetryDelayMin},
		{5, 16 * failoverRetryDelayMin},
		{6, failoverRetryDelayMax}, // 32 x 30s, capped
		{1000, failoverRetryDelayMax},
	}
	for _, tc := range testCases {
		if got := failoverRetryDelay(tc.failures); got != tc.expected {
			t.Errorf("failoverRetryDelay(%d) = %v, want %v", tc.failures, got, tc.expected)
		}
	}
}
