package scrapers

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	models "github.com/diadata-org/lumina-library/models"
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

// TestCollectorRestartDoesNotBlockLoop checks that a slow config read for a scraper restart
// runs off the Collector loop: triggers are still served while it hangs, and a second failover
// for the same exchange doesn't start another read.
func TestCollectorRestartDoesNotBlockLoop(t *testing.T) {
	release := make(chan struct{})
	var reads atomic.Int32
	orig := readExchangePairs
	readExchangePairs = func(exchanges []string, branch string) ([]models.ExchangePair, error) {
		reads.Add(1)
		<-release
		return nil, errors.New("config unavailable")
	}
	defer func() { readExchangePairs = orig }()

	tradesblockChannel := make(chan map[string]models.TradesBlock)
	triggerChannel := make(chan time.Time)
	failoverChannel := make(chan string)
	var wg sync.WaitGroup
	Collector(nil, nil, tradesblockChannel, triggerChannel, failoverChannel, "", &wg)

	send := func(name string, f func()) {
		t.Helper()
		done := make(chan struct{})
		go func() { f(); close(done) }()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("%s blocked: Collector loop is not serving", name)
		}
	}

	send("first failover", func() { failoverChannel <- "SomeExchange" })
	send("duplicate failover", func() { failoverChannel <- "SomeExchange" })
	send("trigger", func() {
		triggerChannel <- time.Now()
		<-tradesblockChannel
	})
	if n := reads.Load(); n != 1 {
		t.Errorf("config reads = %d, want 1", n)
	}

	// After the failed read the exchange is no longer pending, so a new failover reads again.
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for reads.Load() < 2 && time.Now().Before(deadline) {
		send("failover after failure", func() { failoverChannel <- "SomeExchange" })
		time.Sleep(10 * time.Millisecond)
	}
	if n := reads.Load(); n < 2 {
		t.Errorf("config reads after failed restart = %d, want 2", n)
	}
}
