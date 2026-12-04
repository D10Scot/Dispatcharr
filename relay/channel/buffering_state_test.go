package channel

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/D10Scot/Dispatcharr/relay/buffer"
	"github.com/D10Scot/Dispatcharr/relay/ffmpeg"
)

// endableTranscode is a TranscodeSource whose Run spawns nothing: each Run
// hands the test the attempt's context and returns when the test sends on
// end (or the attempt is cancelled), so the test drives the run loop's
// retries and failovers one attempt at a time. The embedded TranscodeSource
// supplies attach and setGeneration, so runAttempt attaches it as it would a
// real one.
type endableTranscode struct {
	*TranscodeSource
	started chan context.Context
	end     chan error
}

func newEndableTranscode(url string) endableTranscode {
	return endableTranscode{
		TranscodeSource: &TranscodeSource{Command: "ffmpeg", URL: url},
		started:         make(chan context.Context, 4),
		end:             make(chan error),
	}
}

func (s endableTranscode) Run(ctx context.Context, _ io.Writer) error {
	s.started <- ctx
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-s.end:
		return err
	}
}

// reader is a fresh stderr reader for one attempt, as Run builds one: a new
// detector each time.
func (s endableTranscode) reader() *stderrReader {
	return &stderrReader{source: s.TranscodeSource, cancel: func() {}, tool: ffmpeg.ToolFFmpeg, toolKnown: true,
		detector: ffmpeg.Detector{Threshold: 1.0, Timeout: time.Second}}
}

func (s endableTranscode) awaitRun(t *testing.T) {
	t.Helper()
	select {
	case <-s.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the source's next attempt never ran")
	}
}

// bufferingOnEndable is a channel switched, by an operator's Advance, from a
// flowing primary (so it is already active) onto `first`, whose attempt has
// started and whose stderr has put the channel in buffering.
func bufferingOnEndable(t *testing.T, id string, tuning Tuning, resolver Resolver, first endableTranscode) *Channel {
	t.Helper()
	m := NewManager(ManagerConfig{BudgetBytes: buffer.TSPacketSize * 400})
	t.Cleanup(m.StopAll)
	ch, release := attachWith(t, m, id, flowingSource{}, tuning, resolver)
	t.Cleanup(release)
	waitFor(t, "the channel to go active", 10*time.Second, func() bool { return ch.State() == StateActive })

	if !ch.Advance(Resolved{Source: first, Info: SourceInfo{URL: first.URL, StreamID: 2, M3UProfileID: 1}}, false) {
		t.Fatal("the switch onto the transcode source was refused")
	}
	first.awaitRun(t)
	first.reader().line(staleRecord("0.5x"))
	if got := ch.State(); got != StateBuffering {
		t.Fatalf("state = %s after a sub-threshold record, want buffering", got)
	}
	return ch
}

// A SAME-URL RETRY AFTER BUFFERING MUST LEAVE BUFFERING. The buffering
// detector is per attempt: TranscodeSource.Run builds a fresh one each time.
// The attempt that buffered ends (a clean EOF, a crash, a dead-air
// reconnect), the run loop retries the same URL, and the new attempt runs at
// speed -- which its fresh detector reports as Steady, never Ended, so
// nothing took the channel out of the `buffering` the previous attempt left.
func TestASameURLRetryAfterBufferingLeavesTheBufferingState(t *testing.T) {
	t.Parallel()
	src := newEndableTranscode("http://provider.invalid/slow.ts")
	ch := bufferingOnEndable(t, "retry-after-buffering", transcodeTuning(1.0, time.Minute), &fakeResolver{}, src)

	src.end <- errors.New("the transcode process exited")
	src.awaitRun(t) // the retry, on the same source
	src.reader().line(staleRecord("1.5x"))
	if got := ch.State(); got != StateActive {
		t.Fatalf("state = %s on a same-URL retry running at speed, want active: the previous attempt's buffering outlived its detector, and the new attempt's Steady never clears it", got)
	}
}

// A RUN-LOOP FAILOVER AFTER BUFFERING MUST LEAVE BUFFERING: the health
// monitor's switch. failover() switches with no clear of its own (only the
// buffering-timeout path clears), so the next source, running at speed,
// inherited the old source's `buffering` for its whole life.
func TestAHealthMonitorFailoverAfterBufferingLeavesTheBufferingState(t *testing.T) {
	t.Parallel()
	next := newEndableTranscode("http://provider.invalid/next.ts")
	resolver := &fakeResolver{answers: []Resolved{{Source: next, Info: SourceInfo{URL: next.URL, StreamID: 3, M3UProfileID: 1}}}}
	src := newEndableTranscode("http://provider.invalid/slow.ts")
	ch := bufferingOnEndable(t, "health-after-buffering", transcodeTuning(1.0, time.Minute), resolver, src)

	// What monitorHealth does when it decides to switch an unstable stream.
	ch.mu.Lock()
	ch.needsSwitch = true
	cancel := ch.cancelAttempt
	ch.mu.Unlock()
	cancel()

	next.awaitRun(t)
	if got := ch.Source().StreamID; got != 3 {
		t.Fatalf("the channel is on stream %d, want the health monitor's failover to stream 3", got)
	}
	next.reader().line(staleRecord("1.5x"))
	if got := ch.State(); got != StateActive {
		t.Fatalf("state = %s after the health_monitor failover onto a source at speed, want active: the old source's buffering survived the switch", got)
	}
}

// The run loop's other failover, max_retries_exceeded: the buffering source
// fails out its retries and the loop switches with no clear of its own.
func TestAMaxRetriesFailoverAfterBufferingLeavesTheBufferingState(t *testing.T) {
	t.Parallel()
	next := newEndableTranscode("http://provider.invalid/next.ts")
	resolver := &fakeResolver{answers: []Resolved{{Source: next, Info: SourceInfo{URL: next.URL, StreamID: 3, M3UProfileID: 1}}}}
	tuning := transcodeTuning(1.0, time.Minute)
	tuning.MaxRetries = 1
	src := newEndableTranscode("http://provider.invalid/slow.ts")
	ch := bufferingOnEndable(t, "retries-after-buffering", tuning, resolver, src)

	src.end <- errors.New("the transcode process exited")
	next.awaitRun(t)
	if got := ch.Source().StreamID; got != 3 {
		t.Fatalf("the channel is on stream %d, want the max_retries_exceeded failover to stream 3", got)
	}
	next.reader().line(staleRecord("1.5x"))
	if got := ch.State(); got != StateActive {
		t.Fatalf("state = %s after the max_retries_exceeded failover onto a source at speed, want active: the old source's buffering survived the switch", got)
	}
}

// A SUPERSEDED CHILD'S RECORD THAT PASSED THE GENERATION GATE MUST NOT SET
// BUFFERING AFTER THE SWITCH. reportProgress's gate and the buffering write
// were separate critical sections: a first sub-threshold record could pass
// the gate, an operator's Advance could then switch (and clear), and the
// record's write would land after it -- buffering, and channel_buffering,
// against the operator's new source. The interleaving is made deterministic
// without a production seam: the detector reads its clock between the gate
// and the write, so the test's clock performs the Advance there, on the
// reader's own goroutine, and waits for the new source's attempt to start
// so the next attempt's own clear has already run when the write lands.
func TestASupersededChildsRecordThatPassedTheGateCannotSetBufferingAfterTheSwitch(t *testing.T) {
	t.Parallel()
	events := &eventLog{}
	m := NewManager(ManagerConfig{BudgetBytes: buffer.TSPacketSize * 400, Events: events})
	t.Cleanup(m.StopAll)
	ch, release := attachWith(t, m, "gate-then-switch", flowingSource{}, transcodeTuning(1.0, time.Second), &fakeResolver{})
	t.Cleanup(release)
	waitFor(t, "the channel to go active", 10*time.Second, func() bool { return ch.State() == StateActive })

	src := &TranscodeSource{Command: "ffmpeg", URL: "http://provider.invalid/primary.ts"}
	src.attach(ch)
	src.setGeneration(ch.sourceGenForTest())

	operator := newHeldTranscode(nil)
	var once sync.Once
	clock := func() time.Time {
		once.Do(func() {
			if !ch.Advance(Resolved{Source: operator, Info: SourceInfo{URL: "http://provider.invalid/operator.ts", StreamID: 2, M3UProfileID: 1}}, false) {
				t.Error("the operator's switch was refused")
			}
			operator.awaitRun(t)
		})
		return time.Unix(1_700_000_000, 0)
	}
	reader := &stderrReader{source: src, cancel: func() {}, tool: ffmpeg.ToolFFmpeg, toolKnown: true,
		detector: ffmpeg.Detector{Threshold: 1.0, Timeout: time.Second, Now: clock}}

	reader.line(staleRecord("0.5x"))
	if got := ch.Source().StreamID; got != 2 {
		t.Fatalf("the channel is on stream %d, want the operator's stream 2", got)
	}
	if n := len(events.of("channel_buffering")); n != 0 {
		t.Errorf("channel_buffering raised %d times, want 0: the superseded child's record passed the generation gate before the switch and raised buffering against the operator's new source after it", n)
	}
	if got := ch.State(); got != StateActive {
		t.Fatalf("state = %s, want active: the superseded child's record passed the generation gate before the switch and set buffering on the operator's new source after it", got)
	}
}

// sourceGenForTest is the channel's current source generation, read under mu.
func (c *Channel) sourceGenForTest() uint64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.sourceGen
}

// lingeringSource flows like flowingSource, but once cancelled it does not
// return until the test closes release: the superseded attempt is still
// winding down, as a real transcode child is for up to ffmpeg.KillWait, so
// the next attempt -- and runAttempt's own clear -- cannot have started.
type lingeringSource struct {
	release chan struct{}
}

func (s lingeringSource) Run(ctx context.Context, sink io.Writer) error {
	err := flowingSource{}.Run(ctx, sink)
	<-s.release
	return err
}

// lingeringChannel is staleReaderChannel's shape on a lingeringSource
// primary: a running channel, a resolver holding `answers`, and a stderr
// reader attached as the running attempt's would be.
func lingeringChannel(t *testing.T, id string, answers []Resolved) (*Channel, *stderrReader, *time.Time) {
	t.Helper()
	primary := lingeringSource{release: make(chan struct{})}
	m := NewManager(ManagerConfig{BudgetBytes: buffer.TSPacketSize * 400})
	t.Cleanup(m.StopAll)
	ch, release := attachWith(t, m, id, primary, transcodeTuning(1.0, time.Second), &fakeResolver{answers: answers})
	t.Cleanup(release)
	// Cleanups run last-in first-out: the superseded attempt is let go
	// before the client's release and StopAll wait on the channel.
	t.Cleanup(func() { close(primary.release) })
	waitFor(t, "the channel to go active", 10*time.Second, func() bool { return ch.State() == StateActive })

	now := time.Unix(1_700_000_000, 0)
	src := &TranscodeSource{Command: "ffmpeg", URL: "http://provider.invalid/primary.ts"}
	src.attach(ch)
	reader := &stderrReader{source: src, cancel: func() {}, tool: ffmpeg.ToolFFmpeg, toolKnown: true,
		detector: ffmpeg.Detector{Threshold: 1.0, Timeout: time.Second, Now: func() time.Time { return now }}}
	reader.line(staleRecord("0.5x"))
	if got := ch.State(); got != StateBuffering {
		t.Fatalf("state = %s after a sub-threshold record, want buffering", got)
	}
	return ch, reader, &now
}

// THE SWITCH ITSELF LEAVES BUFFERING, NOT ONLY THE NEXT ATTEMPT. runAttempt
// clears a stale buffering state as each attempt starts, but the attempt the
// switch superseded may take a while to return (a transcode child gets up to
// ffmpeg.KillWait), and the switch's own clear is what covers that window.
// The superseded attempt is held open here, so the next attempt's clear
// cannot stand in for the one under test.
func TestABufferingFailoverLeavesBufferingBeforeTheSupersededAttemptReturns(t *testing.T) {
	t.Parallel()
	ch, reader, now := lingeringChannel(t, "linger-failover", []Resolved{{
		Source: flowingSource{},
		Info:   SourceInfo{URL: "http://provider.invalid/alternate.ts", StreamID: 2, M3UProfileID: 1},
	}})
	*now = now.Add(2 * time.Second)
	reader.line(staleRecord("0.6x"))
	if got := ch.Source().StreamID; got != 2 {
		t.Fatalf("the channel is on stream %d, want the buffering failover's stream 2", got)
	}
	if got := ch.State(); got == StateBuffering {
		t.Fatal("state = buffering after the buffering failover, with the superseded attempt still winding down: the switch did not clear it, and the next attempt's clear has not run")
	} else if got != StateActive {
		t.Fatalf("state = %s, want active", got)
	}
}

// The operator's half of the same window.
func TestAnOperatorAdvanceLeavesBufferingBeforeTheSupersededAttemptReturns(t *testing.T) {
	t.Parallel()
	ch, _, _ := lingeringChannel(t, "linger-advance", nil)
	if !ch.Advance(Resolved{
		Source: flowingSource{},
		Info:   SourceInfo{URL: "http://provider.invalid/operator.ts", StreamID: 2, M3UProfileID: 1},
	}, false) {
		t.Fatal("the operator's switch was refused")
	}
	if got := ch.State(); got == StateBuffering {
		t.Fatal("state = buffering after the operator's switch, with the superseded attempt still winding down: the switch did not clear it, and the next attempt's clear has not run")
	} else if got != StateActive {
		t.Fatalf("state = %s, want active", got)
	}
}

// A SUPERSEDED CHILD'S TIMEOUT THAT PASSED THE GENERATION GATE MUST NOT FAIL
// THE OPERATOR'S CHOICE OVER. reportProgress's gate, the detector's verdict
// and failover()'s switchMu were three separate steps: a sub-threshold record
// from the old child could pass the gate, an operator's Advance could take
// switchMu and switch, and the detector's TimedOut would then call
// failoverFromBuffering, which asked next-source and switched the channel
// AWAY from the stream the operator had just chosen -- spending a switch
// and raising channel_failover against a source that never buffered. The
// interleaving is made deterministic as the test above makes it: the
// detector reads its clock inside the second record's Observe, after that
// record passed the gate, so the test's clock performs the Advance there.
// The first read (the first record's Started) performs nothing, because a
// switch there would drop the second record at the gate and prove nothing.
func TestASupersededChildsTimeoutThatPassedTheGateCannotFailTheOperatorsChoiceOver(t *testing.T) {
	t.Parallel()
	events := &eventLog{}
	logs := &captureLog{}
	m := NewManager(ManagerConfig{BudgetBytes: buffer.TSPacketSize * 400, Events: events, Log: logs.logger()})
	t.Cleanup(m.StopAll)
	resolver := &fakeResolver{answers: []Resolved{{
		Source: flowingSource{},
		Info:   SourceInfo{URL: "http://provider.invalid/alternate.ts", StreamID: 3, M3UProfileID: 1},
	}}}
	ch, release := attachWith(t, m, "gate-then-switch-timeout", flowingSource{}, transcodeTuning(1.0, time.Second), resolver)
	t.Cleanup(release)
	waitFor(t, "the channel to go active", 10*time.Second, func() bool { return ch.State() == StateActive })

	src := &TranscodeSource{Command: "ffmpeg", URL: "http://provider.invalid/primary.ts"}
	src.attach(ch)
	src.setGeneration(ch.sourceGenForTest())

	operator := newHeldTranscode(nil)
	t0 := time.Unix(1_700_000_000, 0)
	reads := 0
	clock := func() time.Time {
		reads++
		switch reads {
		case 1:
			return t0
		case 2:
			if !ch.Advance(Resolved{Source: operator, Info: SourceInfo{URL: "http://provider.invalid/operator.ts", StreamID: 2, M3UProfileID: 1}}, false) {
				t.Error("the operator's switch was refused")
			}
			operator.awaitRun(t)
		}
		return t0.Add(2 * time.Second)
	}
	reader := &stderrReader{source: src, cancel: func() {}, tool: ffmpeg.ToolFFmpeg, toolKnown: true,
		detector: ffmpeg.Detector{Threshold: 1.0, Timeout: time.Second, Now: clock}}

	reader.line(staleRecord("0.5x")) // Started, at the old child's current generation
	switchesBefore := ch.switchCount()
	reader.line(staleRecord("0.6x")) // passes the gate; the Advance lands inside Observe; TimedOut
	switchesAfter := ch.switchCount()

	if reads < 2 {
		t.Fatalf("the detector read its clock %d times, want at least 2: the second record never reached Observe, so the interleaving under test did not happen", reads)
	}
	if n := len(resolver.requests()); n != 0 {
		t.Errorf("next-source was asked %d times, want 0: the superseded child's timeout passed the generation gate before the operator's switch and asked for a buffering failover after it", n)
	}
	if got := ch.Source().StreamID; got != 2 {
		t.Errorf("the channel is on stream %d, want the operator's stream 2: the superseded child's timeout failed the operator's choice over", got)
	}
	if n := len(events.of("channel_failover")); n != 0 {
		t.Errorf("channel_failover raised %d times, want 0: the superseded child's timeout was reported as a failover of the operator's source", n)
	}
	if switchesAfter != switchesBefore {
		t.Errorf("the switch budget moved from %d to %d, want unchanged: the superseded child's timeout spent a switch", switchesBefore, switchesAfter)
	}
	if got := logs.String(); strings.Contains(got, "failed to switch to the next stream after a buffering timeout") {
		t.Errorf("the superseded child's reader logged a failed switch after the operator's switch succeeded: a refusal for a stale generation is not a failure, and the reader must return quietly:\n%s", got)
	}
}
