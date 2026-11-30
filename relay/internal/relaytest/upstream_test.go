package relaytest

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

// DeadAirOn is the moment a test chooses, not a byte count: the response is
// paced and flowing until the channel closes, and silent after it.
func TestDeadAirOnKeepsTheResponseFlowingUntilItIsClosedThenGoesSilent(t *testing.T) {
	on := make(chan struct{})
	up := NewUpstream(Config{Rate: 8, DeadAirOn: on})
	defer up.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, up.URL(), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	var got atomic.Int64
	go func() {
		buf := make([]byte, WriteChunk)
		for {
			n, err := resp.Body.Read(buf)
			got.Add(int64(n))
			if err != nil {
				return
			}
		}
	}()

	// Flowing while the gate is open: well past anything one chunk holds.
	deadline := time.Now().Add(10 * time.Second)
	for got.Load() < 5*WriteChunk {
		if time.Now().After(deadline) {
			t.Fatalf("the response did not flow before DeadAirOn closed: %d bytes", got.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(on)

	// Let what was already in flight land, then no byte may arrive at all.
	time.Sleep(700 * time.Millisecond)
	settled := got.Load()
	time.Sleep(700 * time.Millisecond)
	if now := got.Load(); now != settled {
		t.Fatalf("%d bytes arrived after DeadAirOn closed and the in-flight data settled: the stall did not hold", now-settled)
	}
}
