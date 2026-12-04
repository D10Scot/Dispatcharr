package channel

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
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

// pendingForTest is the parked source's stream id (0 when none), read under
// mu without taking it.
func (c *Channel) pendingForTest() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.pending == nil {
		return 0
	}
	return c.pending.Info.StreamID
}

// A BUFFERING FAILOVER'S PARK CANNOT OVERWRITE A LATER OPERATOR'S CHOICE.
// failoverFromBuffering switched under switchMu and parked the new source
// after releasing it, so an operator's Advance could take switchMu in
// between, apply its own source and park it, and the buffering failover's
// park then overwrote it: the run loop adopted the failover's source while
// the channel's metadata named the operator's, and channel_failover came
// after the operator's stream_switch. No hook reaches the window between
// the release and the park, so this drives the switch itself
// (bufferingSwitch) and asserts what must be true the moment it returns,
// with switchMu released: the source is parked and the switch counted.
// That the park is made under the lock, rather than merely before the
// return, is pinned by reading. The operator's Advance in that window is
// then the last park, and the one the loop adopts.
func TestAnOperatorAdvanceAfterABufferingFailoverIsNotOverwrittenByTheFailoversPark(t *testing.T) {
	t.Parallel()
	m := NewManager(ManagerConfig{BudgetBytes: buffer.TSPacketSize * 400})
	t.Cleanup(m.StopAll)
	failoverSource := newHeldTranscode(nil)
	resolver := &fakeResolver{answers: []Resolved{{
		Source: failoverSource,
		Info:   SourceInfo{URL: "http://provider.invalid/alternate.ts", StreamID: 3, M3UProfileID: 1},
	}}}
	ch, release := attachWith(t, m, "park-under-switchmu", flowingSource{}, transcodeTuning(1.0, time.Second), resolver)
	t.Cleanup(release)
	waitFor(t, "the channel to go active", 10*time.Second, func() bool { return ch.State() == StateActive })

	switchesBefore := ch.switchCount()
	// The first result (the attempt's cancel) is not used: the Advance below
	// cancels the running attempt itself.
	_, result := ch.bufferingSwitch(context.Background(), ch.sourceGenForTest())
	if result != bufferingSwitched {
		t.Fatalf("bufferingSwitch = %d, want bufferingSwitched", result)
	}
	if got := ch.pendingForTest(); got != 3 {
		t.Errorf("parked stream = %d when the buffering switch released switchMu, want the failover's stream 3: the park is made after the release, so an operator's Advance in that window has its own park overwritten", got)
	}
	if got := ch.switchCount(); got != switchesBefore+1 {
		t.Errorf("switch count = %d when the buffering switch released switchMu, want %d: the switch was counted after the release", got, switchesBefore+1)
	}

	operator := newHeldTranscode(nil)
	if !ch.Advance(Resolved{Source: operator, Info: SourceInfo{URL: "http://provider.invalid/operator.ts", StreamID: 2, M3UProfileID: 1}}, false) {
		t.Fatal("the operator's switch was refused")
	}
	select {
	case <-failoverSource.started:
		t.Fatal("the run loop ran the buffering failover's source after the operator's switch: the failover's park overwrote the operator's")
	case ctx := <-operator.started:
		if ctx.Err() != nil {
			t.Fatalf("the operator's source was cancelled at once: %v", ctx.Err())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("neither source ran after the operator's switch")
	}
	if got := ch.Source().StreamID; got != 2 {
		t.Errorf("the channel's metadata names stream %d, want the operator's stream 2", got)
	}
}

// onEventSink records every event and runs do, once, on the first event of
// type typ, synchronously on the goroutine that raised it. do is set before
// the action that leads to that event, which orders the write before the
// read.
type onEventSink struct {
	eventLog
	typ  string
	once sync.Once
	do   func()
}

func (s *onEventSink) Emit(e Event) {
	s.eventLog.Emit(e)
	if e.Type == s.typ && s.do != nil {
		s.once.Do(s.do)
	}
}

// onLogHandler discards every record and runs do on the n-th record whose
// message is msg, synchronously on the goroutine that logged it. do may log:
// the handler holds no lock while it runs.
type onLogHandler struct {
	msg  string
	n    int32
	seen *atomic.Int32
	do   func(time.Time)
	// count, when set, counts the records whose message is countMsg.
	countMsg string
	count    *atomic.Int32
}

func (h onLogHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h onLogHandler) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h onLogHandler) WithGroup(string) slog.Handler            { return h }
func (h onLogHandler) Handle(_ context.Context, r slog.Record) error {
	if h.count != nil && r.Message == h.countMsg {
		h.count.Add(1)
	}
	if r.Message == h.msg && h.seen.Add(1) == h.n {
		h.do(time.Now())
	}
	return nil
}

// AN OPERATOR'S ADVANCE WITH NO ATTEMPT RUNNING IS ADOPTED BEFORE THE OLD
// SOURCE RUNS AGAIN, AND NO ATTEMPT IS ANNOUNCED FOR IT. An Advance that
// lands between attempts -- in the retry backoff -- applies its source and
// parks it with no attempt to cancel. The run loop took a parked source
// only after an attempt returned, so it ran the OLD source again first,
// under the new generation and with the channel's metadata naming the
// operator's choice; a healthy old source played on indefinitely. Adopted
// after the next attempt was announced, it raised a channel_reconnect for a
// reconnect that was never made (at a failure count above zero) and logged
// a "connection attempt" that was never made. The Advance is made from the record that
// announces the backoff, on the run goroutine, with no attempt running.
func TestAnOperatorAdvanceWithNoAttemptRunningIsAdoptedBeforeTheOldSourceRunsAgain(t *testing.T) {
	t.Parallel()
	events := &eventLog{}
	var seen, attempts atomic.Int32
	var chp atomic.Pointer[Channel]
	operator := newHeldTranscode(nil)
	handler := onLogHandler{msg: "reconnecting after a connection failure", n: 1, seen: &seen, do: func(time.Time) {
		if !chp.Load().Advance(Resolved{Source: operator, Info: SourceInfo{URL: "http://provider.invalid/operator.ts", StreamID: 2, M3UProfileID: 1}}, false) {
			t.Error("the operator's switch was refused")
		}
	}, countMsg: "connection attempt", count: &attempts}
	m := NewManager(ManagerConfig{BudgetBytes: buffer.TSPacketSize * 400, Events: events, Log: slog.New(handler)})
	t.Cleanup(m.StopAll)
	old := newEndableTranscode("http://provider.invalid/primary.ts")
	ch, release := attachWith(t, m, "advance-between-attempts", old, testTuning(), &fakeResolver{})
	t.Cleanup(release)
	chp.Store(ch)
	old.awaitRun(t)
	old.end <- errors.New("upstream reset")

	select {
	case <-old.started:
		t.Fatalf("the old source ran again after the operator's switch, which landed with no attempt running and parked stream 2: the run loop took the parked source only after an attempt, so the old source played under metadata naming stream %d", ch.Source().StreamID)
	case ctx := <-operator.started:
		if ctx.Err() != nil {
			t.Fatalf("the operator's source was cancelled at once: %v", ctx.Err())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("neither source ran after the operator's switch")
	}
	if got := ch.Source().StreamID; got != 2 {
		t.Errorf("the channel's metadata names stream %d, want the operator's stream 2", got)
	}
	if n := len(events.of("channel_reconnect")); n != 0 {
		t.Errorf("channel_reconnect raised %d times, want 0: the old source's next attempt was announced and then the operator's parked source adopted in its place, so the reconnect was never made", n)
	}
	if n := attempts.Load(); n != 2 {
		t.Errorf("\"connection attempt\" logged %d times, want 2 (the old source's first, the operator's first): an attempt was announced and then the operator's parked source adopted in its place, so it was never made", n)
	}
}

// AN OPERATOR'S ADVANCE AS RETRIES RUN OUT IS ADOPTED, NOT FAILED OVER ON
// TOP OF. The Advance lands after the last attempt ended and before the run
// loop's max_retries_exceeded failover; it parks its source. The failover
// then asked next-source about the source the operator had replaced and
// switched the channel to its answer, so the operator's choice was
// overridden (or, adopted later, played under the failover's metadata).
// The Advance is made from the connection_failed channel_error, which the
// loop raises between the last attempt and the failover.
func TestAnOperatorAdvanceAsRetriesRunOutIsAdoptedInsteadOfAFailover(t *testing.T) {
	t.Parallel()
	sink := &onEventSink{typ: "channel_error"}
	m := NewManager(ManagerConfig{BudgetBytes: buffer.TSPacketSize * 400, Events: sink})
	t.Cleanup(m.StopAll)
	old := newEndableTranscode("http://provider.invalid/primary.ts")
	failoverSource := newHeldTranscode(nil)
	resolver := &fakeResolver{answers: []Resolved{{
		Source: failoverSource,
		Info:   SourceInfo{URL: "http://provider.invalid/alternate.ts", StreamID: 3, M3UProfileID: 1},
	}}}
	tuning := testTuning()
	tuning.MaxRetries = 1
	ch, release := attachWith(t, m, "advance-as-retries-run-out", old, tuning, resolver)
	t.Cleanup(release)
	old.awaitRun(t)
	switchesBefore := ch.switchCount()

	operator := newHeldTranscode(nil)
	sink.do = func() {
		if !ch.Advance(Resolved{Source: operator, Info: SourceInfo{URL: "http://provider.invalid/operator.ts", StreamID: 2, M3UProfileID: 1}}, false) {
			t.Error("the operator's switch was refused")
		}
	}
	old.end <- errors.New("upstream reset")

	select {
	case <-failoverSource.started:
		t.Fatalf("the max_retries_exceeded failover's source ran after the operator's switch parked stream 2: the failover was made on top of the operator's choice (metadata names stream %d)", ch.Source().StreamID)
	case ctx := <-operator.started:
		if ctx.Err() != nil {
			t.Fatalf("the operator's source was cancelled at once: %v", ctx.Err())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("neither source ran after the operator's switch")
	}
	if n := len(resolver.requests()); n != 0 {
		t.Errorf("next-source was asked %d times, want 0: the run loop failed over on top of the operator's parked switch", n)
	}
	if got := ch.Source().StreamID; got != 2 {
		t.Errorf("the channel's metadata names stream %d, want the operator's stream 2: the failover renamed the channel after the operator's switch", got)
	}
	if got := ch.switchCount(); got != switchesBefore {
		t.Errorf("switch count = %d, want %d: adopting the operator's parked switch spent a switch", got, switchesBefore)
	}
}

// backoffAdvance drives an old source through `failures` failed attempts
// and makes an operator's Advance from the failures-th "reconnecting after
// a connection failure" record, through advance (synchronous, or from a
// goroutine). It returns how long after that record the operator's source
// started, and the backoff the record announced.
func backoffAdvance(t *testing.T, id string, failures int, advance func(do func())) (time.Duration, time.Duration) {
	t.Helper()
	var seen atomic.Int32
	var logged atomic.Int64
	var ch *Channel
	var chMu sync.Mutex
	operator := newHeldTranscode(nil)
	do := func() {
		chMu.Lock()
		c := ch
		chMu.Unlock()
		if !c.Advance(Resolved{Source: operator, Info: SourceInfo{URL: "http://provider.invalid/operator.ts", StreamID: 2, M3UProfileID: 1}}, false) {
			t.Error("the operator's switch was refused")
		}
	}
	handler := onLogHandler{msg: "reconnecting after a connection failure", n: int32(failures), seen: &seen, do: func(at time.Time) {
		logged.Store(at.UnixNano())
		advance(do)
	}}
	m := NewManager(ManagerConfig{BudgetBytes: buffer.TSPacketSize * 400, Log: slog.New(handler)})
	t.Cleanup(m.StopAll)
	old := newEndableTranscode("http://provider.invalid/primary.ts")
	tuning := testTuning()
	tuning.MaxRetries = failures + 2
	c, release := attachWith(t, m, id, old, tuning, &fakeResolver{})
	t.Cleanup(release)
	chMu.Lock()
	ch = c
	chMu.Unlock()
	for i := 0; i < failures; i++ {
		old.awaitRun(t)
		old.end <- errors.New("upstream reset")
	}
	select {
	case <-old.started:
		t.Fatal("the old source ran again after the operator's switch during the retry backoff")
	case <-operator.started:
	case <-time.After(10 * time.Second):
		t.Fatal("neither source ran after the operator's switch")
	}
	started := time.Now()
	return started.Sub(time.Unix(0, logged.Load())), retryBackoff(failures)
}

// AN OPERATOR'S ADVANCE CUTS THE RETRY BACKOFF SHORT. An Advance that lands
// while the run loop waits out a retry backoff has no attempt to cancel; the
// loop waited the backoff out (up to three seconds) before it noticed the
// parked source. The Advance here lands mid-wait, from a goroutine, 50 ms
// into the fourth failure's 1 s backoff (long enough that a loaded -race
// run cannot push the goroutine past it); the operator's source must start
// before the backoff would have ended.
func TestAnOperatorAdvanceDuringTheRetryBackoffCutsItShort(t *testing.T) {
	t.Parallel()
	elapsed, wait := backoffAdvance(t, "advance-mid-backoff", 4, func(do func()) {
		go func() {
			time.Sleep(50 * time.Millisecond)
			do()
		}()
	})
	if elapsed >= wait {
		t.Fatalf("the operator's source started %v after the backoff began, want under the %v backoff: the operator's switch waited the backoff out", elapsed, wait)
	}
}

// The same, with the Advance made before the wait begins (from the record
// that announces the fourth failure's 1 s backoff): the drain of a stale
// signal must not swallow it.
func TestAnOperatorAdvanceJustBeforeTheRetryBackoffSkipsIt(t *testing.T) {
	t.Parallel()
	elapsed, wait := backoffAdvance(t, "advance-before-backoff", 4, func(do func()) { do() })
	if elapsed >= wait {
		t.Fatalf("the operator's source started %v after the backoff was announced, want under the %v backoff: the operator's switch parked before the wait began and the wait ran anyway", elapsed, wait)
	}
}

// inFailureRecord reports whether the caller is the run loop recording an
// attempt's failure: recordFailure here, failureCounter.record before it.
func inFailureRecord() bool {
	pcs := make([]uintptr, 32)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for {
		f, more := frames.Next()
		if strings.HasSuffix(f.Function, "Channel).recordFailure") || strings.HasSuffix(f.Function, "failureCounter).record") {
			return true
		}
		if !more {
			return false
		}
	}
}

// advanceAtFailureRecord is a channel on an endable old source whose first
// attempt fails, with an operator's Advance made from the clock read of the
// run loop's failure record: after the post-attempt check found nothing
// parked, and before the failure is counted.
func advanceAtFailureRecord(t *testing.T, id string, maxRetries int) (*Channel, heldTranscode, endableTranscode, heldTranscode, *fakeResolver, *eventLog) {
	t.Helper()
	var armed atomic.Bool
	var chp atomic.Pointer[Channel]
	operator := newHeldTranscode(nil)
	clock := func() time.Time {
		if armed.Load() && inFailureRecord() && armed.CompareAndSwap(true, false) {
			if !chp.Load().Advance(Resolved{Source: operator, Info: SourceInfo{URL: "http://provider.invalid/operator.ts", StreamID: 2, M3UProfileID: 1}}, false) {
				t.Error("the operator's switch was refused")
			}
		}
		return time.Now()
	}
	events := &eventLog{}
	m := NewManager(ManagerConfig{BudgetBytes: buffer.TSPacketSize * 400, Now: clock, Events: events})
	t.Cleanup(m.StopAll)
	old := newEndableTranscode("http://provider.invalid/primary.ts")
	failoverSource := newHeldTranscode(nil)
	resolver := &fakeResolver{answers: []Resolved{{Source: failoverSource, Info: SourceInfo{URL: "http://provider.invalid/alternate.ts", StreamID: 3, M3UProfileID: 1}}}}
	tuning := testTuning()
	tuning.MaxRetries = maxRetries
	ch, release := attachWith(t, m, id, old, tuning, resolver)
	t.Cleanup(release)
	chp.Store(ch)
	old.awaitRun(t)
	armed.Store(true)
	old.end <- errors.New("upstream reset")
	return ch, operator, old, failoverSource, resolver, events
}

// awaitOperator waits for the operator's source to start, failing if the
// old or the failover's source starts instead.
func awaitOperator(t *testing.T, ch *Channel, operator heldTranscode, old endableTranscode, failoverSource heldTranscode, why string) {
	t.Helper()
	select {
	case ctx := <-operator.started:
		if ctx.Err() != nil {
			t.Fatalf("the operator's source was cancelled at once: %v", ctx.Err())
		}
	case <-old.started:
		t.Fatal("the old source ran again after the operator's switch")
	case <-failoverSource.started:
		t.Fatalf("the failover's source ran after the operator's switch (metadata names stream %d)", ch.Source().StreamID)
	case <-time.After(5 * time.Second):
		t.Fatalf("neither source ran in 5 s after the operator's switch: %s (failures=%d, parked stream=%d, metadata stream=%d)", why, ch.failureCount(), ch.pendingForTest(), ch.Source().StreamID)
	}
}

// AN OLD SOURCE'S FAILURE IS NOT CHARGED TO THE OPERATOR'S SOURCE, AND
// CANNOT WEDGE THE RUN LOOP. The Advance lands after the attempt returned and
// the post-attempt check found nothing parked, but before the failure was
// recorded: the switch cleared the count, and the old source's failure was
// then recorded against the operator's source. At MaxRetries 1 that count
// was at its bound when failover() adopted the park, so the inner loop could
// not start and the outer loop spun with no source running.
func TestAnOldSourcesFailureRecordedAfterAnAdvanceCannotWedgeTheRunLoop(t *testing.T) {
	t.Parallel()
	ch, operator, old, failoverSource, resolver, events := advanceAtFailureRecord(t, "advance-at-record-1", 1)
	awaitOperator(t, ch, operator, old, failoverSource, "the old source's failure was charged to the adopted source at the retry bound, so the inner loop never started it")
	if n := len(resolver.requests()); n != 0 {
		t.Errorf("next-source was asked %d times, want 0", n)
	}
	if got := ch.Source().StreamID; got != 2 {
		t.Errorf("the channel's metadata names stream %d, want the operator's stream 2", got)
	}
	if n := len(events.of("channel_error")); n != 0 {
		t.Errorf("channel_error raised %d times, want 0: the old source's failure after the operator's switch was counted against the operator's source", n)
	}
}

// The same interleaving at a retry bound above one: no wedge, but the old
// source's failure was charged to the operator's source and the operator's
// first attempt announced as a reconnect.
func TestAnOldSourcesFailureRecordedAfterAnAdvanceIsNotChargedToTheOperatorsSource(t *testing.T) {
	t.Parallel()
	ch, operator, old, failoverSource, _, events := advanceAtFailureRecord(t, "advance-at-record-3", 3)
	awaitOperator(t, ch, operator, old, failoverSource, "the operator's source never started")
	if got := ch.failureCount(); got != 0 {
		t.Errorf("failure count = %d as the operator's source runs, want 0: the old source's failure was charged to the operator's source", got)
	}
	if n := len(events.of("channel_reconnect")); n != 0 {
		t.Errorf("channel_reconnect raised %d times, want 0: the operator's first attempt was announced as a reconnect, because the old source's failure was charged to it", n)
	}
}

// ADOPTING A PARKED SOURCE CLEARS THE FAILURE HISTORY. The Advance's switch
// clears the count and its park follows in a later critical section; a
// failure the run loop records between the two is counted against a cleared
// counter and is not seen by the record's own park check. At MaxRetries 1
// that count is at its bound, and failover() adopts the park: unless the
// adoption clears the history, the inner loop cannot start the operator's
// source. The test holds the run loop in its record's clock read until the
// switch has cleared the count (stream_switch is raised between the clear
// and the park), and holds the Advance there until the failure is counted.
func TestAdoptingAParkedSourceClearsAFailureCountedBetweenTheSwitchAndThePark(t *testing.T) {
	t.Parallel()
	var armed atomic.Bool
	inRecord := make(chan struct{})
	cleared := make(chan struct{})
	clock := func() time.Time {
		if armed.Load() && inFailureRecord() && armed.CompareAndSwap(true, false) {
			close(inRecord)
			select {
			case <-cleared:
			case <-time.After(3 * time.Second):
				// On the run goroutine, so Error rather than Fatal. Bounded
				// below awaitOperator's 5 s, so the Error always lands
				// before the test goroutine fails and the test completes.
				t.Error("the Advance's switch never raised stream_switch: the seam between the switch's clear and its park is gone, and the run loop was released without it")
			}
		}
		return time.Now()
	}
	var chp atomic.Pointer[Channel]
	sink := &onEventSink{typ: "stream_switch"}
	sink.do = func() {
		close(cleared)
		waitFor(t, "the old source's failure to be counted", 5*time.Second, func() bool { return chp.Load().failureCount() == 1 })
	}
	m := NewManager(ManagerConfig{BudgetBytes: buffer.TSPacketSize * 400, Now: clock, Events: sink})
	t.Cleanup(m.StopAll)
	old := newEndableTranscode("http://provider.invalid/primary.ts")
	failoverSource := newHeldTranscode(nil)
	resolver := &fakeResolver{answers: []Resolved{{Source: failoverSource, Info: SourceInfo{URL: "http://provider.invalid/alternate.ts", StreamID: 3, M3UProfileID: 1}}}}
	tuning := testTuning()
	tuning.MaxRetries = 1
	ch, release := attachWith(t, m, "advance-clear-then-park", old, tuning, resolver)
	t.Cleanup(release)
	chp.Store(ch)
	old.awaitRun(t)
	armed.Store(true)
	old.end <- errors.New("upstream reset")
	select {
	case <-inRecord:
	case <-time.After(10 * time.Second):
		t.Fatal("the run loop never read its clock while recording the old source's failure: inFailureRecord no longer matches the record's frame (recordFailure), so the seam this test holds is gone")
	}

	operator := newHeldTranscode(nil)
	if !ch.Advance(Resolved{Source: operator, Info: SourceInfo{URL: "http://provider.invalid/operator.ts", StreamID: 2, M3UProfileID: 1}}, false) {
		t.Fatal("the operator's switch was refused")
	}
	awaitOperator(t, ch, operator, old, failoverSource, "the adopted source inherited a failure count at the retry bound, so the inner loop never started it")
	if n := len(resolver.requests()); n != 0 {
		t.Errorf("next-source was asked %d times, want 0", n)
	}
	if got := ch.Source().StreamID; got != 2 {
		t.Errorf("the channel's metadata names stream %d, want the operator's stream 2", got)
	}
}

// silentAfterWriteSource is a deadAirSource that, once cancelled, calls
// onCancel (once) before returning, so a test can act while the attempt the
// health monitor ended has not yet returned.
type silentAfterWriteSource struct {
	onCancel func()
	once     *sync.Once
}

func (s silentAfterWriteSource) Run(ctx context.Context, sink io.Writer) error {
	err := deadAirSource{packets: 8, lastWrite: &timeCell{}}.Run(ctx, sink)
	if ctx.Err() != nil && s.onCancel != nil {
		s.once.Do(s.onCancel)
	}
	return err
}

func deadAirTuning() Tuning {
	tuning := testTuning()
	tuning.ConnectionTimeout = 300 * time.Millisecond
	tuning.HealthCheckInterval = 50 * time.Millisecond
	return tuning
}

// A HEALTH-MONITOR SWITCH RAISED AGAINST A SOURCE THE OPERATOR HAS REPLACED
// DOES NOT FAIL OVER ON TOP OF THE OPERATOR'S CHOICE. The monitor sets
// needs_switch on a dead-air source and cancels its attempt; the operator's
// Advance lands before that attempt has returned (a real ffmpeg takes up to
// ffmpeg.KillWait). The run loop adopted the operator's source after the
// attempt, and the still-set flag then ran the health_monitor failover,
// which asked next-source and switched away from the operator's stream.
func TestAHealthMonitorSwitchAgainstAReplacedSourceDoesNotFailOverTheOperatorsChoice(t *testing.T) {
	t.Parallel()
	m := NewManager(ManagerConfig{BudgetBytes: buffer.TSPacketSize * 400})
	t.Cleanup(m.StopAll)
	alternate := newHeldTranscode(nil)
	resolver := &fakeResolver{answers: []Resolved{{Source: alternate, Info: SourceInfo{URL: "http://provider.invalid/alternate.ts", StreamID: 3, M3UProfileID: 1}}}}
	operator := newHeldTranscode(nil)
	var chp atomic.Pointer[Channel]
	advanced := make(chan bool, 1)
	source := silentAfterWriteSource{once: &sync.Once{}, onCancel: func() {
		c := chp.Load()
		if !c.flagSet(&c.needsSwitch) {
			advanced <- false
			return
		}
		advanced <- c.Advance(Resolved{Source: operator, Info: SourceInfo{URL: "http://provider.invalid/operator.ts", StreamID: 2, M3UProfileID: 1}}, false)
	}}
	ch, release := attachWith(t, m, "stale-needs-switch", source, deadAirTuning(), resolver)
	t.Cleanup(release)
	chp.Store(ch)

	select {
	case ok := <-advanced:
		if !ok {
			t.Fatal("the attempt ended without the health monitor's switch request, or the operator's switch was refused")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the health monitor never ended the dead-air attempt")
	}
	select {
	case <-alternate.started:
		t.Fatalf("the health_monitor failover ran on top of the operator's adopted source: next-source asked %d times, metadata names stream %d", len(resolver.requests()), ch.Source().StreamID)
	case ctx := <-operator.started:
		if ctx.Err() != nil {
			t.Fatalf("the operator's source was cancelled at once: %v", ctx.Err())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("neither source ran after the operator's switch")
	}
	if n := len(resolver.requests()); n != 0 {
		t.Errorf("next-source was asked %d times, want 0: a health-monitor switch request raised against the replaced source failed the operator's choice over", n)
	}
	if got := ch.Source().StreamID; got != 2 {
		t.Errorf("the channel's metadata names stream %d, want the operator's stream 2", got)
	}
}

// THE HEALTH-MONITOR FAILOVER ADOPTS A PARKED SOURCE, AND SPENDS NO SWITCH
// ON IT. The monitor ends a dead-air attempt; the operator's Advance lands
// after the attempt returned and the run loop decided to leave for the
// switch (from its "stream needs to switch" record), before the
// health_monitor failover. The failover adopts the park instead of asking
// next-source, and an operator's switch is not counted against
// MAX_STREAM_SWITCHES.
func TestTheHealthMonitorFailoverAdoptsAParkedOperatorSwitchWithoutCountingIt(t *testing.T) {
	t.Parallel()
	var seen atomic.Int32
	var chp atomic.Pointer[Channel]
	operator := newHeldTranscode(nil)
	handler := onLogHandler{msg: "stream needs to switch", n: 1, seen: &seen, do: func(time.Time) {
		if !chp.Load().Advance(Resolved{Source: operator, Info: SourceInfo{URL: "http://provider.invalid/operator.ts", StreamID: 2, M3UProfileID: 1}}, false) {
			t.Error("the operator's switch was refused")
		}
	}}
	m := NewManager(ManagerConfig{BudgetBytes: buffer.TSPacketSize * 400, Log: slog.New(handler)})
	t.Cleanup(m.StopAll)
	alternate := newHeldTranscode(nil)
	resolver := &fakeResolver{answers: []Resolved{{Source: alternate, Info: SourceInfo{URL: "http://provider.invalid/alternate.ts", StreamID: 3, M3UProfileID: 1}}}}
	ch, release := attachWith(t, m, "health-adopts-park", silentAfterWriteSource{once: &sync.Once{}}, deadAirTuning(), resolver)
	t.Cleanup(release)
	chp.Store(ch)
	switchesBefore := ch.switchCount()

	select {
	case <-alternate.started:
		t.Fatalf("the health_monitor failover asked next-source on top of the operator's parked switch (metadata names stream %d)", ch.Source().StreamID)
	case ctx := <-operator.started:
		if ctx.Err() != nil {
			t.Fatalf("the operator's source was cancelled at once: %v", ctx.Err())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("neither source ran after the operator's switch")
	}
	if n := len(resolver.requests()); n != 0 {
		t.Errorf("next-source was asked %d times, want 0", n)
	}
	if got := ch.switchCount(); got != switchesBefore {
		t.Errorf("switch count = %d, want %d: the health_monitor branch counted the operator's parked switch against MAX_STREAM_SWITCHES", got, switchesBefore)
	}
}

// A STALE BACKOFF SIGNAL DOES NOT CUT A LATER BACKOFF SHORT. An Advance with
// no attempt running signals the backoff; when its park is adopted elsewhere
// (here by the run loop's failure record, the Advance being made from that
// record's clock read) the signal is left unread. The adopted source's first
// failure must then wait its whole backoff: without the drain, the stale
// signal ended it at once.
func TestAStaleAdvanceSignalDoesNotCutALaterBackoffShort(t *testing.T) {
	t.Parallel()
	var armed atomic.Bool
	var chp atomic.Pointer[Channel]
	operator := newEndableTranscode("http://provider.invalid/operator.ts")
	clock := func() time.Time {
		if armed.Load() && inFailureRecord() && armed.CompareAndSwap(true, false) {
			if !chp.Load().Advance(Resolved{Source: operator, Info: SourceInfo{URL: "http://provider.invalid/operator.ts", StreamID: 2, M3UProfileID: 1}}, false) {
				t.Error("the operator's switch was refused")
			}
		}
		return time.Now()
	}
	var seen atomic.Int32
	var logged atomic.Int64
	handler := onLogHandler{msg: "reconnecting after a connection failure", n: 1, seen: &seen, do: func(at time.Time) { logged.Store(at.UnixNano()) }}
	m := NewManager(ManagerConfig{BudgetBytes: buffer.TSPacketSize * 400, Now: clock, Log: slog.New(handler)})
	t.Cleanup(m.StopAll)
	old := newEndableTranscode("http://provider.invalid/primary.ts")
	ch, release := attachWith(t, m, "stale-signal", old, testTuning(), &fakeResolver{})
	t.Cleanup(release)
	chp.Store(ch)
	old.awaitRun(t)
	armed.Store(true)
	old.end <- errors.New("upstream reset") // the Advance parks and signals; the failure record adopts the park
	operator.awaitRun(t)
	operator.end <- errors.New("upstream reset")
	operator.awaitRun(t)
	if n := seen.Load(); n != 1 {
		t.Fatalf("%d backoffs were announced, want 1 (the operator's source's)", n)
	}
	elapsed := time.Since(time.Unix(0, logged.Load()))
	if wait := retryBackoff(1); elapsed < wait {
		t.Fatalf("the operator's source was retried %v after its backoff began, want at least the %v backoff: a signal left by the earlier Advance, whose park the failure record adopted, cut the wait short", elapsed, wait)
	}
}

// THE FAILURE COUNTER IS WRITTEN UNDER mu. An operator's Advance clears the
// count (applySwitch, under mu) from its own goroutine while the run loop
// records the attempt's failure; with the record outside mu the two were a
// data race. This pins recordFailure's lock only, and only under -race: an
// Advance is fired from a second goroutine 0 to 40 µs after the attempt's
// end, which draws the race in well under a second when the lock is
// missing. It can miss the interleaving on a given run but cannot fail
// falsely. failureCount's lock on the run loop's read of the count is
// pinned by reading.
func TestTheFailureCounterIsNotRacedByAnAdvanceAroundAnAttemptsEnd(t *testing.T) {
	t.Parallel()
	for i := 0; i < 300; i++ {
		m := NewManager(ManagerConfig{BudgetBytes: buffer.TSPacketSize * 400})
		old := newEndableTranscode("http://provider.invalid/primary.ts")
		ch, release := attachWith(t, m, "failure-counter-race", old, testTuning(), &fakeResolver{})
		var attempt context.Context
		select {
		case attempt = <-old.started:
		case <-time.After(10 * time.Second):
			t.Fatalf("iteration %d: the old source never ran", i)
		}
		operator := newHeldTranscode(nil)
		go func(delay time.Duration) {
			time.Sleep(delay)
			ch.Advance(Resolved{Source: operator, Info: SourceInfo{URL: "http://provider.invalid/operator.ts", StreamID: 2, M3UProfileID: 1}}, false)
		}(time.Duration(i%40) * time.Microsecond)
		// The Advance may land first and cancel the old attempt, which then
		// returns on its own and never reads end.
		select {
		case old.end <- errors.New("upstream reset"):
		case <-attempt.Done():
		}
		select {
		case <-operator.started:
		case <-time.After(5 * time.Second):
			t.Fatalf("iteration %d: the operator's source never ran (failures=%d)", i, ch.failureCount())
		}
		release()
		m.StopAll()
	}
}

// stableThenSilent writes, lets 31 seconds pass on the channel's clock and
// writes again (so the connection reads as stable, past the monitor's
// 30-second threshold), lets another 31 pass (past its action cooldown), and
// then goes silent. Once cancelled it calls onCancel, then closes ended.
type stableThenSilent struct {
	payload  []byte
	offset   *atomic.Int64
	onCancel func()
	ended    chan struct{}
}

func (s stableThenSilent) Run(ctx context.Context, sink io.Writer) error {
	if _, err := sink.Write(s.payload); err != nil {
		return err
	}
	s.offset.Add(int64(31 * time.Second))
	if _, err := sink.Write(s.payload); err != nil {
		return err
	}
	s.offset.Add(int64(31 * time.Second))
	<-ctx.Done()
	if s.onCancel != nil {
		s.onCancel()
	}
	if s.ended != nil {
		close(s.ended)
	}
	return ctx.Err()
}

// A STALLED SOURCE ADOPTED OVER A HEALTH RECONNECT IS STILL ACTED ON BY THE
// HEALTH MONITOR. The monitor raises needs_reconnect on a stable source that
// stalled and cancels it; an operator's Advance lands before that attempt
// returns, and the run loop adopts the operator's source after it. The loop
// clears needs_reconnect only on the pass that falls through to the failure
// accounting, which the adoption skips, so the flag stayed set against the
// operator's source and shut the monitor's own `if not needs_reconnect`
// guard: when that source stalled after a stable run in its turn, nothing
// ever cancelled it. Adoption clears the flag with the rest of what belonged
// to the replaced source.
func TestAStalledSourceAdoptedOverAHealthReconnectIsStillActedOnByTheMonitor(t *testing.T) {
	t.Parallel()
	_, payload := assetFile(t, 8)
	var offset atomic.Int64
	clock := func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }
	m := NewManager(ManagerConfig{BudgetBytes: buffer.TSPacketSize * 400, Now: clock})
	t.Cleanup(m.StopAll)
	var chp atomic.Pointer[Channel]
	operatorEnded := make(chan struct{})
	operator := stableThenSilent{payload: payload, offset: &offset, ended: operatorEnded}
	flagAtAdvance := make(chan bool, 1)
	first := stableThenSilent{payload: payload, offset: &offset, onCancel: func() {
		c := chp.Load()
		flagAtAdvance <- c.flagSet(&c.needsReconnect)
		if !c.Advance(Resolved{Source: operator, Info: SourceInfo{URL: "http://provider.invalid/operator.ts", StreamID: 2, M3UProfileID: 1}}, false) {
			t.Error("the operator's switch was refused")
		}
	}}
	ch, release := attachWith(t, m, "stale-needs-reconnect", first, deadAirTuning(), &fakeResolver{})
	t.Cleanup(release)
	chp.Store(ch)

	select {
	case set := <-flagAtAdvance:
		if !set {
			t.Fatal("the monitor cancelled the first source without raising needs_reconnect: the stable-run reconnect this test needs did not happen")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the monitor never cancelled the first source")
	}
	select {
	case <-operatorEnded:
	case <-time.After(5 * time.Second):
		t.Fatalf("the operator's source stalled after a stable run and the health monitor did not act on it in 5 s (needs_reconnect=%v, healthy=%v, stream=%d): a needs_reconnect raised against the replaced source survived the adoption and shut the monitor's guard", ch.flagSet(&ch.needsReconnect), ch.Healthy(), ch.Source().StreamID)
	}
}

// scriptedSource runs one scripted behaviour per attempt: "fail" returns an
// error at once, "deadair" writes a few packets and goes silent until
// cancelled, "hold" signals held and waits until cancelled. Every attempt
// is reported on attempts, in order.
type scriptedSource struct {
	script   []string
	n        *atomic.Int32
	attempts chan string
}

func (s scriptedSource) Run(ctx context.Context, sink io.Writer) error {
	i := int(s.n.Add(1)) - 1
	step := "hold"
	if i < len(s.script) {
		step = s.script[i]
	}
	s.attempts <- step
	switch step {
	case "fail":
		return errors.New("upstream reset")
	case "deadair":
		return deadAirSource{packets: 8, lastWrite: &timeCell{}}.Run(ctx, sink)
	default:
		<-ctx.Done()
		return ctx.Err()
	}
}

// A HEALTH-MONITOR SWITCH THAT FINDS NO ALTERNATE RETRIES THE SAME SOURCE
// WITH A CLEAR FAILURE HISTORY. "Continue with normal flow" (:428-438): the
// health_monitor failover found nothing, so the loop retries the current
// URL, and the failures the source had before the stall are cleared
// (clearFailures). With MAX_RETRIES 2 and one failure before the stall, a
// failure after it would otherwise exhaust the source at once and ask
// next-source a second time for max_retries_exceeded.
func TestAHealthMonitorSwitchWithNoAlternateRetriesWithAClearFailureHistory(t *testing.T) {
	t.Parallel()
	m := NewManager(ManagerConfig{BudgetBytes: buffer.TSPacketSize * 400})
	t.Cleanup(m.StopAll)
	resolver := &fakeResolver{}
	source := scriptedSource{script: []string{"fail", "deadair", "fail", "hold"}, n: &atomic.Int32{}, attempts: make(chan string, 8)}
	tuning := deadAirTuning()
	tuning.MaxRetries = 2
	ch, release := attachWith(t, m, "health-no-alternate", source, tuning, resolver)
	t.Cleanup(release)

	for _, want := range []string{"fail", "deadair", "fail", "hold"} {
		select {
		case got := <-source.attempts:
			if got != want {
				t.Fatalf("attempt ran %q, want %q", got, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("the %q attempt never ran (next-source asked %d times, state %s): a failure before the health monitor's stall was still counted after its failover found no alternate, so the failure after it exhausted the source", want, len(resolver.requests()), ch.State())
		}
	}
	if n := len(resolver.requests()); n != 1 {
		t.Errorf("next-source was asked %d times, want 1 (the health_monitor failover only)", n)
	}
}

// operatorSwitch is an operator's Advance onto src as stream 2.
func operatorSwitch(src Source) Resolved {
	return Resolved{Source: src, Info: SourceInfo{URL: "http://provider.invalid/operator.ts", StreamID: 2, M3UProfileID: 1}}
}

// awaitApplied waits for an Advance made on another goroutine to return.
func awaitApplied(t *testing.T, applied <-chan bool, seam string) bool {
	t.Helper()
	select {
	case ok := <-applied:
		return ok
	case <-time.After(10 * time.Second):
		t.Fatalf("the operator's Advance was never made: the seam it hangs on (%s) never fired", seam)
		return false
	}
}

// AN OPERATOR'S ADVANCE AS AN ATTEMPT STARTS IS ADOPTED BEFORE THE OLD
// SOURCE RUNS. The Advance lands after the run loop's pre-attempt check
// found nothing parked and before runAttempt published the attempt's
// cancel: it parked its source and found nothing to cancel. The old source
// then ran a whole attempt under the operator's metadata and generation,
// and a healthy one never returned, so the operator's choice was never
// adopted -- and a repeat Advance to the same stream is refused as the URL
// already playing. The Advance is made from the second "connection
// attempt" record, which is logged inside that window.
func TestAnOperatorAdvanceAsAnAttemptStartsIsAdoptedBeforeTheOldSourceRuns(t *testing.T) {
	t.Parallel()
	var seen atomic.Int32
	var chp atomic.Pointer[Channel]
	operator := newHeldTranscode(nil)
	applied := make(chan bool, 1)
	handler := onLogHandler{msg: "connection attempt", n: 2, seen: &seen, do: func(time.Time) {
		applied <- chp.Load().Advance(operatorSwitch(operator), false)
	}}
	m := NewManager(ManagerConfig{BudgetBytes: buffer.TSPacketSize * 400, Log: slog.New(handler)})
	t.Cleanup(m.StopAll)
	old := newEndableTranscode("http://provider.invalid/primary.ts")
	ch, release := attachWith(t, m, "advance-as-attempt-starts", old, testTuning(), &fakeResolver{})
	t.Cleanup(release)
	chp.Store(ch)
	old.awaitRun(t)
	old.end <- errors.New("upstream reset")

	if !awaitApplied(t, applied, `the second "connection attempt" record`) {
		t.Fatal("the operator's switch was refused")
	}
	select {
	case <-old.started:
		t.Fatalf("the old source's next attempt ran after the operator's switch parked stream %d: the Advance landed after the pre-attempt check and before runAttempt published the attempt's cancel, found nothing to cancel, and the old source ran under metadata naming stream %d", ch.pendingForTest(), ch.Source().StreamID)
	case ctx := <-operator.started:
		if ctx.Err() != nil {
			t.Fatalf("the operator's source was cancelled at once: %v", ctx.Err())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("neither source ran after the operator's switch")
	}
	if got := ch.Source().StreamID; got != 2 {
		t.Errorf("the channel's metadata names stream %d, want the operator's stream 2", got)
	}
}

// AN OPERATOR'S ADVANCE QUEUED BEHIND A FAILOVER THAT FINDS NO ALTERNATE IS
// ADOPTED, NOT LOST. failover() holds switchMu across the next-source call,
// so an Advance arriving meanwhile waits; the failover found nothing, the
// run loop gave up and the channel ended, and the Advance then parked its
// source on the ended channel and returned true. The Advance here is made
// from the record the loop logs after the failover released switchMu and
// before it gives up: the exact point a queued Advance gets the lock.
func TestAnOperatorAdvanceAsTheLastFailoverFindsNoAlternateIsAdopted(t *testing.T) {
	t.Parallel()
	var seen atomic.Int32
	var chp atomic.Pointer[Channel]
	operator := newHeldTranscode(nil)
	applied := make(chan bool, 1)
	handler := onLogHandler{msg: "no alternative stream after the switch attempts", n: 1, seen: &seen, do: func(time.Time) {
		applied <- chp.Load().Advance(operatorSwitch(operator), false)
	}}
	m := NewManager(ManagerConfig{BudgetBytes: buffer.TSPacketSize * 400, Log: slog.New(handler)})
	t.Cleanup(m.StopAll)
	old := newEndableTranscode("http://provider.invalid/primary.ts")
	resolver := &fakeResolver{}
	tuning := testTuning()
	tuning.MaxRetries = 1
	ch, release := attachWith(t, m, "advance-no-alternate", old, tuning, resolver)
	t.Cleanup(release)
	chp.Store(ch)
	old.awaitRun(t)
	old.end <- errors.New("upstream reset")

	if !awaitApplied(t, applied, `the "no alternative stream after the switch attempts" record`) {
		t.Fatal("the operator's switch was refused on a channel that had not yet ended")
	}
	select {
	case <-old.started:
		t.Fatal("the old source ran again after the operator's switch")
	case ctx := <-operator.started:
		if ctx.Err() != nil {
			t.Fatalf("the operator's source was cancelled at once: %v", ctx.Err())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("the operator's source never ran though its Advance returned true: the run loop gave up after the failover found no alternate and the channel ended (state %s) with stream %d parked", ch.State(), ch.pendingForTest())
	}
	if n := len(resolver.requests()); n != 1 {
		t.Errorf("next-source was asked %d times, want 1 (the failover that found nothing)", n)
	}
	if got := ch.switchCount(); got != 0 {
		t.Errorf("switch count = %d, want 0: adopting the operator's parked switch spent a switch", got)
	}
}

// AN OPERATOR'S ADVANCE ON A CHANNEL WHOSE RUN LOOP HAS ENDED IS REFUSED.
// Nothing is left to run a parked source, so applying it renamed an ended
// channel, raised a stream_switch for a switch that never happened and
// told the operator it applied.
func TestAnOperatorAdvanceOnAnEndedChannelIsRefused(t *testing.T) {
	t.Parallel()
	events := &eventLog{}
	m := NewManager(ManagerConfig{BudgetBytes: buffer.TSPacketSize * 400, Events: events})
	t.Cleanup(m.StopAll)
	old := newEndableTranscode("http://provider.invalid/primary.ts")
	tuning := testTuning()
	tuning.MaxRetries = 1
	ch, release := attachWith(t, m, "advance-after-end", old, tuning, &fakeResolver{})
	t.Cleanup(release)
	old.awaitRun(t)
	old.end <- errors.New("upstream reset")
	waitFor(t, "the channel to end in error", 10*time.Second, func() bool { return ch.State() == StateError })
	if !ch.Ended() {
		t.Error("Ended() = false on a channel whose run loop has given up")
	}

	operator := newHeldTranscode(nil)
	if ch.Advance(operatorSwitch(operator), false) {
		t.Errorf("Advance returned true on a channel whose run loop has ended: the switch was parked (stream %d) with nothing left to run it", ch.pendingForTest())
	}
	if n := len(events.of("stream_switch")); n != 0 {
		t.Errorf("stream_switch raised %d times, want 0: a switch was announced on an ended channel", n)
	}
	if got := ch.Source().StreamID; got != 1 {
		t.Errorf("the channel's metadata names stream %d, want 1: an ended channel was renamed", got)
	}
	if got := ch.pendingForTest(); got != 0 {
		t.Errorf("parked stream = %d, want none", got)
	}
}

// The same on a channel an operator stopped: the run loop ended on its
// context, and an Advance after that is refused.
func TestAnOperatorAdvanceOnAStoppedChannelIsRefused(t *testing.T) {
	t.Parallel()
	events := &eventLog{}
	m := NewManager(ManagerConfig{BudgetBytes: buffer.TSPacketSize * 400, Events: events})
	t.Cleanup(m.StopAll)
	ch, release := attachWith(t, m, "advance-after-stop", flowingSource{}, testTuning(), &fakeResolver{})
	t.Cleanup(release)
	waitFor(t, "the channel to go active", 10*time.Second, func() bool { return ch.State() == StateActive })
	if ch.Ended() {
		t.Error("Ended() = true on a running channel")
	}
	if !m.Stop("advance-after-stop") {
		t.Fatal("the channel was not stopped")
	}
	if ch.Advance(operatorSwitch(newHeldTranscode(nil)), false) {
		t.Errorf("Advance returned true on a stopped channel: the switch was parked (stream %d) with nothing left to run it", ch.pendingForTest())
	}
	if n := len(events.of("stream_switch")); n != 0 {
		t.Errorf("stream_switch raised %d times, want 0: a switch was announced on a stopped channel", n)
	}
}

// AN OPERATOR'S ADVANCE QUEUED BEHIND A FAILOVER THAT SPENDS THE LAST
// SWITCH IS NOT LOST. The failover succeeds, and its count takes the
// switches past MAX_STREAM_SWITCHES; the run loop's bound then ended the
// channel with the operator's source parked behind it, and Advance had
// returned true. The Advance is queued on switchMu from the failover's own
// "switching stream" record, so which of the two takes the lock first is
// not fixed: either the operator's source runs, or the Advance is refused
// and the channel ends as the failover left it.
func TestAnOperatorAdvanceQueuedBehindTheLastAllowedFailoverIsNotLost(t *testing.T) {
	t.Parallel()
	var seen atomic.Int32
	var chp atomic.Pointer[Channel]
	operator := newHeldTranscode(nil)
	applied := make(chan bool, 1)
	handler := onLogHandler{msg: "switching stream", n: 1, seen: &seen, do: func(time.Time) {
		// On the run goroutine, under switchMu: the Advance must wait for
		// the lock, so it is made from a goroutine of its own.
		go func() { applied <- chp.Load().Advance(operatorSwitch(operator), false) }()
	}}
	events := &eventLog{}
	m := NewManager(ManagerConfig{BudgetBytes: buffer.TSPacketSize * 400, Log: slog.New(handler), Events: events})
	t.Cleanup(m.StopAll)
	old := newEndableTranscode("http://provider.invalid/primary.ts")
	failoverSource := newHeldTranscode(nil)
	resolver := &fakeResolver{answers: []Resolved{{Source: failoverSource, Info: SourceInfo{URL: "http://provider.invalid/alternate.ts", StreamID: 3, M3UProfileID: 1}}}}
	tuning := testTuning()
	tuning.MaxRetries = 1
	tuning.MaxStreamSwitches = 0
	ch, release := attachWith(t, m, "advance-last-switch", old, tuning, resolver)
	t.Cleanup(release)
	chp.Store(ch)
	old.awaitRun(t)
	old.end <- errors.New("upstream reset")

	if awaitApplied(t, applied, `the failover's "switching stream" record`) {
		select {
		case ctx := <-operator.started:
			if ctx.Err() != nil {
				t.Fatalf("the operator's source was cancelled at once: %v", ctx.Err())
			}
		case <-failoverSource.started:
			t.Fatal("the failover's source ran after the operator's switch")
		case <-time.After(10 * time.Second):
			t.Fatalf("the operator's source never ran though its Advance returned true: the failover it queued behind spent the last switch, the run loop's bound ended the channel (state %s) and stream %d stayed parked", ch.State(), ch.pendingForTest())
		}
		return
	}
	waitFor(t, "the channel to end in error", 10*time.Second, func() bool { return ch.State() == StateError })
	if got := ch.Source().StreamID; got != 3 {
		t.Errorf("the channel's metadata names stream %d after a refused Advance, want the failover's stream 3", got)
	}
	if n := len(events.of("stream_switch")); n != 1 {
		t.Errorf("stream_switch raised %d times, want 1 (the failover's): a refused Advance announced a switch", n)
	}
}

// AT THE SWITCH BUDGET, A PARKED OPERATOR SWITCH RUNS, AND NOTHING FAILS
// OVER PAST THE BUDGET. The Advance parks just as the run loop finds the
// budget spent (from the record it logs there): the operator's switch is
// not counted, so its source runs once. When that source fails, the loop
// ends the channel without asking next-source again.
func TestAParkedOperatorSwitchAtTheSwitchBudgetRunsAndNothingFailsOverPastIt(t *testing.T) {
	t.Parallel()
	var seen atomic.Int32
	var chp atomic.Pointer[Channel]
	operator := newEndableTranscode("http://provider.invalid/operator.ts")
	applied := make(chan bool, 1)
	handler := onLogHandler{msg: "stream switch budget spent", n: 1, seen: &seen, do: func(time.Time) {
		applied <- chp.Load().Advance(operatorSwitch(operator), false)
	}}
	m := NewManager(ManagerConfig{BudgetBytes: buffer.TSPacketSize * 400, Log: slog.New(handler)})
	t.Cleanup(m.StopAll)
	old := newEndableTranscode("http://provider.invalid/primary.ts")
	failoverSource := newHeldTranscode(nil)
	resolver := &fakeResolver{answers: []Resolved{
		{Source: failoverSource, Info: SourceInfo{URL: "http://provider.invalid/alternate.ts", StreamID: 3, M3UProfileID: 1}},
		{Source: newHeldTranscode(nil), Info: SourceInfo{URL: "http://provider.invalid/fourth.ts", StreamID: 4, M3UProfileID: 1}},
	}}
	tuning := testTuning()
	tuning.MaxRetries = 1
	tuning.MaxStreamSwitches = 0
	ch, release := attachWith(t, m, "advance-at-budget", old, tuning, resolver)
	t.Cleanup(release)
	chp.Store(ch)
	old.awaitRun(t)
	old.end <- errors.New("upstream reset")

	if !awaitApplied(t, applied, `the "stream switch budget spent" record`) {
		t.Fatal("the operator's switch was refused before the channel ended")
	}
	select {
	case <-operator.started:
	case <-time.After(10 * time.Second):
		t.Fatalf("the operator's source never ran though its Advance returned true: the run loop found the switch budget spent and ended the channel (state %s) with stream %d parked", ch.State(), ch.pendingForTest())
	}
	if got := ch.switchCount(); got != 1 {
		t.Errorf("switch count = %d, want 1 (the failover's): the operator's switch was counted", got)
	}
	operator.end <- errors.New("upstream reset")
	waitFor(t, "the channel to end in error", 10*time.Second, func() bool { return ch.State() == StateError })
	if n := len(resolver.requests()); n != 1 {
		t.Errorf("next-source was asked %d times, want 1: the run loop failed over past the spent switch budget", n)
	}
	select {
	case <-failoverSource.started:
		t.Error("the failover's source ran past the spent switch budget")
	default:
	}
}

// pastTheBudget is a channel whose one allowed switch (MaxStreamSwitches 0)
// was spent by a max_retries_exceeded failover, and on which an operator's
// switch parked from the "stream switch budget spent" record was adopted:
// first is running, past the budget.
func pastTheBudget(t *testing.T, id string, first Source, started func(*testing.T)) (*Channel, *fakeResolver) {
	t.Helper()
	return pastTheBudgetWith(t, id, first, started, ManagerConfig{}, nil)
}

// pastTheBudgetWith is pastTheBudget with the manager's events (and any
// other config but its log and budget) and a hook on the channel's tuning.
func pastTheBudgetWith(t *testing.T, id string, first Source, started func(*testing.T), cfg ManagerConfig, tune func(*Tuning)) (*Channel, *fakeResolver) {
	t.Helper()
	var seen atomic.Int32
	var chp atomic.Pointer[Channel]
	applied := make(chan bool, 1)
	handler := onLogHandler{msg: "stream switch budget spent", n: 1, seen: &seen, do: func(time.Time) {
		applied <- chp.Load().Advance(operatorSwitch(first), false)
	}}
	cfg.BudgetBytes = buffer.TSPacketSize * 400
	cfg.Log = slog.New(handler)
	m := NewManager(cfg)
	t.Cleanup(m.StopAll)
	old := newEndableTranscode("http://provider.invalid/primary.ts")
	resolver := &fakeResolver{answers: []Resolved{
		{Source: newHeldTranscode(nil), Info: SourceInfo{URL: "http://provider.invalid/alternate.ts", StreamID: 3, M3UProfileID: 1}},
		{Source: newHeldTranscode(nil), Info: SourceInfo{URL: "http://provider.invalid/fourth.ts", StreamID: 4, M3UProfileID: 1}},
	}}
	tuning := testTuning()
	tuning.MaxRetries = 1
	tuning.MaxStreamSwitches = 0
	if tune != nil {
		tune(&tuning)
	}
	ch, release := attachWith(t, m, id, old, tuning, resolver)
	t.Cleanup(release)
	chp.Store(ch)
	old.awaitRun(t)
	old.end <- errors.New("upstream reset")
	if !awaitApplied(t, applied, `the "stream switch budget spent" record`) {
		t.Fatal("the first operator switch was refused")
	}
	started(t)
	return ch, resolver
}

// A SECOND OPERATOR SWITCH ON A CHANNEL RUNNING PAST ITS SWITCH BUDGET IS
// ADOPTED. An operator's switch is uncounted, so a channel that gave up its
// last counted switch still runs the operator's source. The run loop judged
// the budget at the top of every outer pass, so the pass a second Advance
// started (its adoption breaks the inner loop) found the count past the
// bound and ended the channel: the Advance returned true, its source never
// ran, and a channel that was playing ended in error.
func TestASecondOperatorSwitchPastTheSwitchBudgetIsAdopted(t *testing.T) {
	t.Parallel()
	first := newHeldTranscode(nil)
	ch, resolver := pastTheBudget(t, "second-switch-past-budget", first, func(t *testing.T) { first.awaitRun(t) })

	second := newHeldTranscode(nil)
	ok := ch.Advance(Resolved{Source: second, Info: SourceInfo{URL: "http://provider.invalid/second.ts", StreamID: 6, M3UProfileID: 1}}, false)
	if !ok {
		t.Fatalf("the second operator switch was refused (state %s): a channel running an operator's source past its budget took no further operator switch", ch.State())
	}
	select {
	case ctx := <-second.started:
		if ctx.Err() != nil {
			t.Fatalf("the second operator source was cancelled at once: %v", ctx.Err())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("the second operator source never ran though its Advance returned true: the pass its adoption started found the switch count past the budget and ended the channel (state %s, ended %v, metadata stream %d, parked %d)", ch.State(), ch.Ended(), ch.Source().StreamID, ch.pendingForTest())
	}
	if got := ch.State(); got == StateError {
		t.Errorf("state = %s while the second operator source runs", got)
	}
	if n := len(resolver.requests()); n != 1 {
		t.Errorf("next-source was asked %d times, want 1", n)
	}
}

// A CHANNEL PAST ITS SWITCH BUDGET STILL GIVES UP ON ITS NEXT REAL FAILURE,
// after a second operator switch as after the first: the source it runs
// failing is what brings the loop back to give up, without a failover past
// the budget.
func TestAChannelPastTheSwitchBudgetGivesUpOnItsNextFailure(t *testing.T) {
	t.Parallel()
	first := newHeldTranscode(nil)
	ch, resolver := pastTheBudget(t, "past-budget-gives-up", first, func(t *testing.T) { first.awaitRun(t) })

	second := newEndableTranscode("http://provider.invalid/second.ts")
	if !ch.Advance(Resolved{Source: second, Info: SourceInfo{URL: "http://provider.invalid/second.ts", StreamID: 6, M3UProfileID: 1}}, false) {
		t.Fatal("the second operator switch was refused")
	}
	select {
	case <-second.started:
	case <-time.After(10 * time.Second):
		t.Fatalf("the second operator source never ran (state %s)", ch.State())
	}
	second.end <- errors.New("upstream reset")
	waitFor(t, "the channel to give up after the source past the budget failed", 10*time.Second, func() bool { return ch.State() == StateError })
	if n := len(resolver.requests()); n != 1 {
		t.Errorf("next-source was asked %d times, want 1: the run loop failed over past the spent switch budget", n)
	}
	if !ch.Ended() {
		t.Error("Ended() = false after the channel gave up")
	}
}

// stopLingeringSource returns only once its channel has been stopped, after its
// attempt was cancelled: an attempt an operator's Advance cancelled that is
// still returning when the stop lands (a real ffmpeg takes up to
// ffmpeg.KillWait).
type stopLingeringSource struct {
	ch      *atomic.Pointer[Channel]
	started chan struct{}
}

func (s stopLingeringSource) Run(ctx context.Context, _ io.Writer) error {
	s.started <- struct{}{}
	<-ctx.Done()
	<-s.ch.Load().ctx.Done()
	return ctx.Err()
}

// A CHANNEL STOPPED WITH A SOURCE PARKED REFUSES A LATER ADVANCE. The stop
// exit went through endSwitching, which adopts a parked source rather than
// closing; the park was dropped and the channel left open, so a later
// Advance was accepted, parked and announced on a stopped channel.
func TestAChannelStoppedWithASourceParkedRefusesALaterAdvance(t *testing.T) {
	t.Parallel()
	events := &eventLog{}
	m := NewManager(ManagerConfig{BudgetBytes: buffer.TSPacketSize * 400, Events: events})
	t.Cleanup(m.StopAll)
	var chp atomic.Pointer[Channel]
	src := stopLingeringSource{ch: &chp, started: make(chan struct{}, 1)}
	ch, release := attachWith(t, m, "stop-with-park", src, testTuning(), &fakeResolver{})
	t.Cleanup(release)
	chp.Store(ch)
	select {
	case <-src.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the source never ran")
	}
	if !ch.Advance(operatorSwitch(newHeldTranscode(nil)), false) {
		t.Fatal("the first operator switch was refused on a running channel")
	}
	if !m.Stop("stop-with-park") {
		t.Fatal("the channel was not stopped")
	}
	third := Resolved{Source: newHeldTranscode(nil), Info: SourceInfo{URL: "http://provider.invalid/third.ts", StreamID: 5, M3UProfileID: 1}}
	if ch.Advance(third, false) {
		t.Errorf("Advance returned true on a channel stopped with a source parked (ended %v, parked %d): the stop exit adopted the park instead of closing the channel to switching", ch.Ended(), ch.pendingForTest())
	}
	if n := len(events.of("stream_switch")); n != 1 {
		t.Errorf("stream_switch raised %d times, want 1 (the switch before the stop)", n)
	}
	if got := ch.pendingForTest(); got != 0 {
		t.Errorf("parked stream = %d on a stopped channel, want none", got)
	}
}

// THE SWITCH BUDGET BOUNDS A HEALTH-MONITOR SWITCH. With MAX_STREAM_SWITCHES
// 0, a source that stalls into a health_monitor failover spends the one
// switch the bound allows (the switch itself happens), and the loop gives up
// before the alternate runs: the budget is judged where the health_monitor
// failover spends it, as it is after max_retries_exceeded.
func TestMaxStreamSwitchesBoundsAHealthMonitorSwitch(t *testing.T) {
	t.Parallel()
	m := NewManager(ManagerConfig{BudgetBytes: buffer.TSPacketSize * 400})
	t.Cleanup(m.StopAll)
	alternate := &int32Counter{}
	resolver := &fakeResolver{answers: []Resolved{{Source: flowingSource{runs: alternate}, Info: SourceInfo{URL: "http://provider.invalid/alt.ts", StreamID: 2}}}}
	source := scriptedSource{script: []string{"deadair"}, n: &atomic.Int32{}, attempts: make(chan string, 8)}
	tuning := deadAirTuning()
	tuning.MaxStreamSwitches = 0
	ch, release := attachWith(t, m, "health-bound", source, tuning, resolver)
	t.Cleanup(release)
	select {
	case <-ch.Done():
	case <-time.After(10 * time.Second):
		t.Fatalf("the channel never ended within 10s (state %q, resolver asked %d times, alternate runs %d): the bound of zero ends the loop after the health monitor's switch", ch.State(), len(resolver.requests()), alternate.get())
	}
	if ch.State() != StateError {
		t.Fatalf("state = %q, want error: the bound of zero ends the loop after the health monitor's switch", ch.State())
	}
	if n := len(resolver.requests()); n != 1 {
		t.Fatalf("the resolver was asked %d times, want 1: the health_monitor switch itself happens", n)
	}
	if alternate.get() != 0 {
		t.Fatal("the alternate ran: the health_monitor switch spent the budget and the loop went on past it")
	}
}

// AN OPERATOR'S SOURCE PAST THE SWITCH BUDGET THAT STALLS ENDS THE CHANNEL
// WITHOUT A FAILOVER, though an alternate is still there. The health monitor
// raises needs_switch on it; the guard before the run loop's failovers finds
// the budget spent and gives up, so next-source is not asked again and no
// further stream_switch is raised.
func TestAnOperatorSourcePastTheSwitchBudgetThatStallsEndsTheChannel(t *testing.T) {
	t.Parallel()
	events := &eventLog{}
	stall := scriptedSource{script: []string{"deadair"}, n: &atomic.Int32{}, attempts: make(chan string, 8)}
	ch, resolver := pastTheBudgetWith(t, "past-budget-stalls", stall, func(t *testing.T) {
		select {
		case <-stall.attempts:
		case <-time.After(10 * time.Second):
			t.Fatal("the operator's stalling source never ran")
		}
	}, ManagerConfig{Events: events}, func(tuning *Tuning) {
		d := deadAirTuning()
		tuning.ConnectionTimeout = d.ConnectionTimeout
		tuning.HealthCheckInterval = d.HealthCheckInterval
	})
	switches := len(events.of("stream_switch"))
	select {
	case <-ch.Done():
	case <-time.After(10 * time.Second):
		t.Fatalf("the channel never ended within 10s after the operator's source stalled (state %q, next-source asked %d times)", ch.State(), len(resolver.requests()))
	}
	if n := len(resolver.requests()); n != 1 {
		t.Errorf("next-source was asked %d times, want 1: the health monitor's switch on a source past the budget failed over past it", n)
	}
	if got := ch.State(); got != StateError {
		t.Errorf("state = %s, want error", got)
	}
	if n := len(events.of("stream_switch")); n != switches {
		t.Errorf("stream_switch raised %d times after the stall, want 0: a switch was made past the budget", n-switches)
	}
}
