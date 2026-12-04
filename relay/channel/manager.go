package channel

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/D10Scot/Dispatcharr/relay/buffer"
	"github.com/D10Scot/Dispatcharr/relay/telemetry"
)

// ManagerConfig is what a Manager needs.
type ManagerConfig struct {
	// BudgetBytes is each channel's ring size. Zero means
	// buffer.MaxBytesPerChannel.
	BudgetBytes int

	// StopWait bounds how long Stop waits for a source goroutine.
	StopWait time.Duration

	// Log is the logger. Nil means slog.Default().
	Log *slog.Logger

	// Now is the clock handed to every ring, injectable so the join-point
	// tests do not sleep. Nil means time.Now.
	Now func() time.Time

	// Events receives every transition a channel reports (events.go). Nil
	// discards them, which is what a test that is not about events wants
	// and what no deployment should run.
	Events EventSink

	// Release gives a channel's provider slot back once its source
	// goroutine has returned, whatever ended it: the one release call per
	// channel (Channel.releaseSlot). Nil means no control plane to tell,
	// which only a test wants.
	Release func(id string, info SourceInfo)

	// Sessions is the HLS session table (Phase 4a-1b), through which a
	// channel's stop marks its sessions STOPPED. Nil means no HLS: every
	// existing caller and test keeps working.
	Sessions SessionEnder

	// Silence is the HLS session table as ReclaimFor judges it (Phase
	// 4a-1c). Nil means only a channel with no client at all is
	// reclaimable, which is every existing caller and test.
	Silence SilenceJudge

	// AfterFunc schedules the linger's end and the shutdown-delay countdown
	// (Phase 4a-3): f runs after d, and the returned stop cancels it, as
	// time.AfterFunc does. Nil means time.AfterFunc; tests inject a fake they
	// fire by hand.
	AfterFunc func(d time.Duration, f func()) (stop func() bool)

	// ReclaimPicked is a test seam only: ReclaimFor runs it with m.mu held
	// and no session-table lock held, between its pick and its re-check, so a
	// test can land a request in exactly that window. Nil in production.
	ReclaimPicked func(picked *Channel)
}

// Manager owns every running channel.
//
// map[string]*Channel behind a sync.RWMutex is the whole of what the
// ownership lease used to buy (spec D2). Nothing here is in Redis, so nothing
// here can fail open the three ways server.py's lease does.
type Manager struct {
	cfg ManagerConfig
	log *slog.Logger

	mu       sync.Mutex
	channels map[string]*Channel
	// starting holds one gate per channel currently being started. A second
	// client arriving mid-start waits on the gate rather than starting a
	// second source, which is what makes "one upstream per channel" a
	// property of the code -- WITHOUT holding the manager lock across the
	// control-plane call, which is what makes one slow control plane cost one
	// tune rather than every tune.
	starting map[string]chan struct{}

	// releasing holds every channel that has left channels but whose provider
	// slot has not come back yet, with when it left (Phase 4a-1c). Guarded by
	// mu and filled only by removeLocked. A blocked tune waits on these
	// rather than missing a slot that is about to free.
	releasing map[*Channel]time.Time
	// now stamps releasing entries and starts ReclaimFor's clock; cfg.Now or
	// time.Now. Never the deadline of a wait: that is real time.
	now func() time.Time
	// afterRemove is an in-package test hook run by removeLocked, with m.mu
	// held, naming the site that removed the channel.
	afterRemove func(c *Channel, site string)
}

// NewManager builds a manager. It starts no goroutines of its own.
func NewManager(cfg ManagerConfig) *Manager {
	if cfg.BudgetBytes <= 0 {
		cfg.BudgetBytes = buffer.MaxBytesPerChannel
	}
	if cfg.StopWait <= 0 {
		cfg.StopWait = 5 * time.Second
	}
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &Manager{
		cfg:       cfg,
		log:       log,
		channels:  map[string]*Channel{},
		starting:  map[string]chan struct{}{},
		releasing: map[*Channel]time.Time{},
		now:       now,
	}
}

// Started is what a start function hands back: the source to run, the tuning
// the channel runs on, what the control plane said about the stream, and the
// resolver the channel fails over through.
//
// A struct rather than a fourth return value: (Source, Tuning, SourceInfo,
// error) is where a signature stops being readable, and 2c-4's ffmpeg source
// adds a fifth. Resolver is nil for a channel with no failover, which is a
// test shape: every tune builds one, because it holds the candidate list
// cached at channel start.
type Started struct {
	Source   Source
	Tuning   Tuning
	Info     SourceInfo
	Resolver Resolver

	// OutputProfiles is the active OutputProfile set the tune's next-source
	// answer carried (2c-7), cached on the channel and refreshed by every
	// later answer a failover receives.
	OutputProfiles OutputProfiles

	// HLSProfile is the channel's HLS Output Profile from the same answer
	// (Phase 4a-1d), refreshed by every later non-degraded answer.
	HLSProfile HLSProfile

	// ChannelPK is the channel's numeric id from the answer (observability
	// O3), the only identity telemetry labels the channel with (D9). Zero
	// when the answer named none: a stream preview, an older control plane.
	ChannelPK int

	// Tune is the publishing tune's span context, which every later
	// relay.failover and relay.stream_switch links to (D11). The zero value
	// links nothing.
	Tune telemetry.SpanRef
}

// Attach returns the channel for id, starting it from start() if it is not
// already running, and registers one client against it.
//
// The returned release function must be called exactly once, and a deferred
// call is the only correct shape: it drops the client and, when that was the
// last one, stops the channel after ShutdownDelay.
//
// `start` is a FUNCTION rather than a value so a second client on a running
// channel never calls the control plane at all -- which is the behaviour
// views.py:712 has today, and the reason next-source runs once per channel
// while output profiles resolve once per client (2b-2's own ruling).
//
// START RUNS OUTSIDE THE MANAGER LOCK. An earlier draft called it while
// holding the lock, on the reasoning that one process needs one mutex where
// Python needs a per-channel init lock plus an ownership lease plus a
// _channels_setting_up set. That reasoning is right about correctness and
// wrong about everything else. start() makes the next-source call, whose own
// budget is two attempts of (2s, 5s) plus a retry delay, and holding the
// manager lock across it serialises every concurrent Attach, Get, Stop and
// release behind one slow control plane. Worse, a panic inside start() left
// the lock held forever: the relay then answered /healthz with 200 while
// every subsequent tune blocked. Demonstrated, and pinned by
// TestAPanickingStartDoesNotWedgeTheManager.
//
// The exclusion that actually matters is preserved by a gate: the caller that
// claims the start publishes a channel under `starting`, later callers wait on
// it and retry, and the gate is closed from a deferred call so a panic wakes
// them instead of stranding them.
func (m *Manager) Attach(id string, client *Client, start func() (Started, error)) (*Channel, func(), error) {
	var gate chan struct{}
	for {
		existing, wait, own, err := m.claim(id, client)
		if err != nil {
			return nil, nil, err
		}
		if existing != nil {
			// No markActive call here: promoteOnFirstChunk (run's own
			// goroutine) is the one mechanism for waiting_for_clients ->
			// active, and it runs regardless of which or how many clients
			// are attached, so a second client's arrival needs no separate
			// trigger.
			return existing, func() { m.release(existing, client.ID) }, nil
		}
		if own != nil {
			gate = own
			break
		}
		// Someone else is starting this channel. Wait for them and look
		// again; they may have succeeded, failed, or panicked.
		<-wait
	}

	// REGISTERED BEFORE start() IS CALLED, so it runs when Attach RETURNS --
	// which is after publish has installed the channel. The ordering is the
	// whole point and it is easy to get subtly wrong: an earlier version
	// closed the gate when the START finished, inside a helper, so a waiter
	// woken by it raced the caller's own map insertion. When the waiter won it
	// found neither a channel nor a gate, claimed a fresh one, and started a
	// SECOND upstream -- a second provider connection with no map entry and
	// nothing that would ever stop it, plus a first client whose release tore
	// down the other client's channel. Measured at 8 concurrent clients: it
	// went wrong within the first few rounds, and -race never flagged it,
	// because an ordering bug is not a data race.
	//
	// A deferred call still runs while a panic unwinds, so this also keeps the
	// panic guarantee the helper was written for.
	defer m.releaseGate(id, gate)

	started, err := start()
	if err != nil {
		// A failed start leaves no channel, and the deferred release lets the
		// next caller claim a fresh gate and try again. A tune that failed is
		// retryable; nothing here caches the failure.
		return nil, nil, err
	}

	c := m.publish(id, client, started)
	return c, func() { m.release(c, client.ID) }, nil
}

// releaseGate clears the start claim and wakes everyone waiting on it. It is
// called from Attach's deferred call and nowhere else, so the close happens
// exactly once and only after the channel is reachable.
func (m *Manager) releaseGate(id string, gate chan struct{}) {
	m.mu.Lock()
	delete(m.starting, id)
	m.mu.Unlock()
	close(gate)
}

// claim inspects the map once, under the lock. It returns exactly one of: a
// running channel with this caller registered against it; a gate to wait on
// because someone else is starting; or a gate this caller now owns.
func (m *Manager) claim(id string, client *Client) (existing *Channel, wait, own chan struct{}, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if c, running := m.channels[id]; running {
		// A FINISHED CHANNEL IS NOT A RUNNING ONE. Once the ring is closed
		// nothing will ever be published to it again, so handing it to a new
		// client serves whatever is left in the buffer and then EOF, with no
		// re-tune and no error -- a channel whose upstream 404'd would answer
		// every later viewer with an empty 200, forever. Drop it here and fall
		// through to a fresh start.
		//
		// The ring, not c.done: the ring closes FIRST inside run's deferred
		// calls, so this covers the whole window from "nothing more will be
		// published" onward rather than just the tail of it.
		//
		// THIS IS THE ONLY PLACE A FINISHED CHANNEL IS DROPPED. An earlier
		// draft also had run() remove itself from the map, which was worse in
		// a way that is easy to miss: with two mechanisms, removing this one
		// changed no test, because the other silently covered for it. One
		// mechanism means the break-check reddens. The cost is that a finished
		// channel nobody re-tunes stays in the map until its last client
		// releases -- and release stops it, so the entry cannot outlive the
		// clients watching it.
		if !c.ring.Closed() {
			if !c.addClient(client) {
				return nil, nil, nil, ErrDuplicateClient
			}
			return c, nil, nil, nil
		}
		m.removeLocked(c, "claim")
	}
	if gate, starting := m.starting[id]; starting {
		return nil, gate, nil, nil
	}
	gate := make(chan struct{})
	m.starting[id] = gate
	return nil, nil, gate, nil
}

// publish installs the started channel and registers its first client.
func (m *Manager) publish(id string, client *Client, started Started) *Channel {
	ctx, cancel := context.WithCancel(context.Background())
	now := m.cfg.Now
	if now == nil {
		now = time.Now
	}
	events := m.cfg.Events
	if events == nil {
		events = discardEvents{}
	}
	var onRunEnd func(*Channel)
	if m.cfg.Sessions != nil {
		onRunEnd = m.runEnded
	}
	c := &Channel{
		afterFunc:  m.cfg.AfterFunc,
		onIdle:     m.StopIfIdle,
		onRunEnd:   onRunEnd,
		released:   make(chan struct{}),
		onReleased: m.released,
		id:         id,
		pk:         started.ChannelPK,
		tuneRef:    started.Tune,
		ring: buffer.New(buffer.Config{
			BudgetBytes: m.cfg.BudgetBytes,
			ChunkBytes:  started.Tuning.ChunkBytes,
			Retention:   started.Tuning.Retention,
			Now:         m.cfg.Now,
		}),
		log:         m.log,
		tuning:      started.Tuning,
		source:      started.Info,
		channelName: started.Info.ChannelName,
		budgetBytes: m.cfg.BudgetBytes,
		outputRegistry: outputRegistry{
			outputs:     map[string]*outputEntry{},
			hlsRegistry: hlsRegistry{hls: map[string]*hlsEntry{}},
		},
		outputProfiles: started.OutputProfiles,
		hlsProfile:     started.HLSProfile,
		startedAt:      now(),
		// Seeded here, not left zero, because state is assigned in this
		// literal rather than through setState: Python writes state and
		// state_changed_at together in initialize_channel
		// (services/channel_service.py:276-380), so a channel has always had
		// one by the time any status read can see it.
		stateChangedAt: now(),
		now:            now,
		resolver:       started.Resolver,
		events:         events,
		release:        m.cfg.Release,
		ctx:            ctx,
		state:          StateInitializing,
		clients:        map[string]*Client{},
		// StreamManager.__init__ (input/manager.py:76-78, :93-96): healthy
		// until the monitor says otherwise, the initial stream already in
		// the tried set, and the failure window from the tune's settings.
		healthy:         true,
		lastData:        now(),
		tried:           map[int]bool{},
		advanced:        make(chan struct{}, 1),
		currentStreamID: started.Info.StreamID,
		failures:        failureCounter{window: started.Tuning.RetryWindow, now: now},
		cancel:          cancel,
		done:            make(chan struct{}),
	}
	if started.Info.StreamID != 0 {
		c.tried[started.Info.StreamID] = true
	}
	// THROUGH addClient, not by seeding the map literal above with
	// {client.ID: client}. addClient is where a registered client gets its
	// transfer counters and its stop signal (clientstats.go, client.go), and
	// the literal skipped both -- so the FIRST client of every channel had a
	// nil meter and could not be stopped by id, while the second and every
	// later one could. Found by
	// TestDeletingOneClientDisconnectsItAndLeavesTheOtherStreaming, whose
	// DELETE reported locally_processed false for a client the registry was
	// listing. One mechanism (Global Constraint 18).
	c.addClient(client)

	m.mu.Lock()
	m.channels[id] = c
	// D9: the UUID -> numeric id map every telemetry carrier resolves a
	// channel through, filled under the same lock as the map entry and
	// emptied by removeLocked under it, so the two never disagree.
	if c.pk > 0 {
		telemetry.Current().ChannelIDs().Set(id, c.pk)
	}
	m.mu.Unlock()

	// channel_start (live_proxy/server.py:832-842), raised where Python
	// raises it: right after the StreamManager is constructed and installed,
	// and before its goroutine starts. stream_name and stream_id are the two
	// details it carries; emit lifts stream_id to the top level and leaves it
	// in details, as emit_event does.
	c.emit("channel_start", map[string]any{
		"stream_name": started.Info.StreamName,
		"stream_id":   started.Info.StreamID,
	})

	go c.run(ctx, started.Source)
	return c
}

// Get returns a running channel, or nil.
func (m *Manager) Get(id string) *Channel {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.channels[id]
}

// Stop tears a channel down immediately, whatever its client count.
func (m *Manager) Stop(id string) bool {
	c := m.take(id)
	if c == nil {
		return false
	}
	// BEFORE c.stop, hence before stopOutputs and the ring's close: an HLS
	// session's owner sweeps its sessions first, so a viewer's next request
	// is a 410 rather than a frozen playlist. The run-ended hook sweeps again
	// after the ring has closed, and that second sweep is load-bearing (see
	// runEnded).
	m.endSessions(c)
	c.setState(StateStopping, nil)
	c.stop(m.cfg.StopWait)
	return true
}

// endSessions marks c's HLS sessions STOPPED and drops the client entries
// they held. It takes the table's mutex and then c.mu, one after the other,
// never nested, and it is safe to call with neither m.mu nor c.mu held.
func (m *Manager) endSessions(c *Channel) {
	if m.cfg.Sessions == nil {
		return
	}
	c.dropHLSClients(m.cfg.Sessions.StopChannel(c))
}

// take removes a channel from the map and returns it, or nil.
func (m *Manager) take(id string) *Channel {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, running := m.channels[id]
	if !running {
		return nil
	}
	m.removeLocked(c, "take")
	return c
}

// removeLocked deletes c from the map (the caller holds m.mu and has checked
// c is the entry) and, IN THE SAME CRITICAL SECTION, puts it into the
// releasing set unless its release has already landed. Every map removal goes
// through here: take, stopIfStillIdle, claim's closed-ring delete and
// ReclaimFor, so "inserted in the same critical section as the delete" is a
// property of the code rather than of four call sites.
func (m *Manager) removeLocked(c *Channel, site string) {
	delete(m.channels, c.id)
	// The UUID's mapping goes with the map entry, so a line the channel logs
	// after this (its stop, its release) renders channel_id "0" in the JSON
	// and OTLP sinks: no id, never the UUID. The safe direction; the docs
	// page (observability O7) says so.
	telemetry.Current().ChannelIDs().Delete(c.id)
	select {
	case <-c.released:
	default:
		m.releasing[c] = m.now()
	}
	if m.afterRemove != nil {
		m.afterRemove(c, site)
	}
}

// released is the channel's onReleased: close released and forget the
// releasing entry under one lock, so insertion and removal are ordered.
func (m *Manager) released(c *Channel) {
	m.mu.Lock()
	defer m.mu.Unlock()
	close(c.released)
	delete(m.releasing, c)
}

// StopAll tears every channel down, CONCURRENTLY, and returns once every one
// of them has stopped or timed out.
//
// Concurrent since 2c-8, and the drain is why. Stop waits up to
// cfg.StopWait (5s) for one channel's source goroutine, so a sequential walk
// costs N x StopWait in the worst case -- ten channels is fifty seconds
// against a supervisord stopwaitsecs of twenty, which SIGKILLs the process
// mid-teardown and loses every release and every channel_stop. Concurrent,
// the whole sweep costs StopWait however many channels there are, because
// the waits overlap.
//
// Nothing here is shared between the goroutines: each takes its own channel
// out of the map under m.mu (take) and then works on an object nobody else
// holds.
func (m *Manager) StopAll() {
	var wg sync.WaitGroup
	for _, id := range m.ids() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m.Stop(id)
		}()
	}
	wg.Wait()
}

func (m *Manager) ids() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	ids := make([]string, 0, len(m.channels))
	for id := range m.channels {
		ids = append(ids, id)
	}
	return ids
}

// 2c-3 changes exactly two things here and preserves everything else: the drop
// names a client, and the delay comes off the channel's own Tuning rather than
// the manager's config (it is a channel-start-time setting, parity-matrix row
// 5). The drop stays OUTSIDE m.mu and the decision stays inside
// stopIfStillIdle, which is 2c-2's fix and is correct with a registry for the
// same reason it is correct with a counter: claim's addClient and
// stopIfStillIdle's re-check are both under m.mu, so whichever runs first is
// the one acted on and the other sees the consequence.
func (m *Manager) release(c *Channel, clientID string) {
	if remaining := c.dropClient(clientID); remaining > 0 {
		return
	}
	m.stopWhenIdle(c)
}

// stopWhenIdle is release's decision once the channel has no client: stop it
// at once, or after its ShutdownDelay, re-checking the count when it acts.
//
// A lingering HLS pipeline holds the channel (Phase 4a-3): nothing is armed
// while the hold lasts, so a channel_shutdown_delay countdown starts only when
// the client count and the hold are both zero. The linger's own end asks this
// question again.
func (m *Manager) stopWhenIdle(c *Channel) {
	if c.lingerHeld() {
		return
	}
	if c.tuning.ShutdownDelay <= 0 {
		m.stopIfStillIdle(c)
		return
	}
	c.schedule(c.tuning.ShutdownDelay, func() {
		m.stopIfStillIdle(c)
	})
}

// StopIfIdle is release's idle decision without the drop, for a caller that
// has already removed a client entry by other means (an HLS session's stop):
// a channel that still has a client is left alone; one with none is stopped
// at once or after ShutdownDelay, exactly as the last client's release would.
func (m *Manager) StopIfIdle(c *Channel) {
	if c.Clients() > 0 {
		return
	}
	m.stopWhenIdle(c)
}

// EndHLSSessions drops the client entries of sessions the table has marked
// STOPPED and then asks the idle question the last client's release would
// have. Called only off the channel's own goroutines: the run-ended hook's
// goroutine and the HLS failure watcher.
func (m *Manager) EndHLSSessions(c *Channel, stopped []StoppedClient) {
	c.dropHLSClients(stopped)
	m.StopIfIdle(c)
}

// runEnded is the channel's run-ended hook: its source goroutine has returned,
// the ring is closed and its outputs are stopped. It fires on EVERY run's
// end, Manager.Stop's included, and that is load-bearing: Stop sweeps the
// sessions before it stops the channel, so an entry whose AttachHLS succeeded
// before the stop can still add its session after that sweep and activate on
// an already-ready pipeline. This sweep, after the ring closed, is what marks
// that session STOPPED. Usually it finds nothing.
func (m *Manager) runEnded(c *Channel) {
	stopped := m.cfg.Sessions.StopChannel(c)
	if len(stopped) > 0 {
		m.EndHLSSessions(c, stopped)
	}
}

// AttachExisting registers client against c only while c is still the running
// channel under its id and its ring is open: a resume of an HLS session. It
// never starts a channel and never waits on a start in progress -- a channel
// that stopped, is starting again or has been replaced by a different one
// under the same id answers ErrChannelAbsent.
func (m *Manager) AttachExisting(c *Channel, client *Client) (func(), error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if running, ok := m.channels[c.id]; !ok || running != c || c.ring.Closed() {
		return nil, ErrChannelAbsent
	}
	if !c.addClient(client) {
		return nil, ErrDuplicateClient
	}
	return func() { m.release(c, client.ID) }, nil
}

// stopIfStillIdle re-checks c's client count and, if it is still zero,
// removes c from the map and tears it down -- both under m.mu, in the same
// critical section claim() uses to read the map and call addClient.
//
// THE RE-CHECK MUST HAPPEN UNDER m.mu, and that is the whole fix (found by a
// downstream reviewer, verified here before being trusted): dropClient()
// above only touches c.mu, so the moment between it returning zero and this
// method's own lock acquisition is a window in which claim() can run to
// completion -- see the map, find the ring not yet closed, and addClient()
// -- entirely unaware that the caller that dropped to zero already decided
// to stop this channel. Re-reading Clients() here, under the same lock
// claim() holds across its own check-and-addClient, makes the two mutually
// exclusive: whichever runs first is the one whose view of "is this channel
// idle" is the one that is acted on, and the other sees the consequence
// (either the channel is already gone from the map, or Clients() is back
// above zero and this call is a no-op). Demonstrated at roughly one race in
// several thousand rounds by TestAReleaseCannotStopAChannelAConcurrentAttachJustJoined
// against the pre-fix code (a plain c.Clients() == 0 check taken outside the
// lock): a client attaching at that exact instant was handed a channel that
// stopIfStillIdle then tore down anyway, in the same round.
//
// The identity check (`existing == c`) guards a narrower case than the race
// above: by the time this runs, id's map entry might already be a DIFFERENT,
// newer channel (this one's ring closed on its own and a fresh tune
// replaced it in claim() before this call ever got the lock). Deleting the
// map entry unconditionally in that case would remove the wrong channel.
// Tearing down c itself is still correct and safe either way -- c.stop is
// idempotent-ish (context.CancelFunc more than once is a no-op, and a select
// on an already-closed c.done returns immediately) -- so this always runs it
// once Clients() reads zero, and only touches the map when c is still the
// entry it names.
func (m *Manager) stopIfStillIdle(c *Channel) {
	stop := func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		if c.Clients() != 0 || c.lingerHeld() {
			return false
		}
		if existing, ok := m.channels[c.id]; ok && existing == c {
			m.removeLocked(c, "stopIfStillIdle")
		}
		return true
	}()
	if !stop {
		return
	}
	m.endSessions(c)
	c.setState(StateStopping, nil)
	c.stop(m.cfg.StopWait)
}

// Snapshot is every channel the manager holds, in id order.
//
// The list endpoint's source. Ordered so the payload is stable between polls;
// build_live_channel_stats_data's own order is a Redis SCAN's, which is
// arbitrary and not a contract.
func (m *Manager) Snapshot() []*Channel {
	m.mu.Lock()
	out := make([]*Channel, 0, len(m.channels))
	for _, c := range m.channels {
		out = append(out, c)
	}
	m.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].id < out[j].id })
	return out
}

// ChannelStates counts the running channels by state: M1's observation.
func (m *Manager) ChannelStates() map[string]int {
	out := map[string]int{}
	for _, c := range m.Snapshot() {
		out[string(c.State())]++
	}
	return out
}

// ClientCounts groups every running channel's clients by channel, output
// format and Output Profile: M2's observation. A channel with no numeric id
// (a stream preview) is not counted: its only identity is a secret.
func (m *Manager) ClientCounts() []telemetry.ClientCount {
	type key struct {
		format  string
		profile int
	}
	var out []telemetry.ClientCount
	for _, c := range m.Snapshot() {
		if c.pk <= 0 {
			continue
		}
		counts := map[key]int{}
		for _, cl := range c.ClientSnapshot() {
			k := key{format: cl.OutputFormat}
			if cl.OutputProfileID != nil {
				k.profile = *cl.OutputProfileID
			}
			counts[k]++
		}
		keys := make([]key, 0, len(counts))
		for k := range counts {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].format != keys[j].format {
				return keys[i].format < keys[j].format
			}
			return keys[i].profile < keys[j].profile
		})
		for _, k := range keys {
			out = append(out, telemetry.ClientCount{ChannelID: c.pk, Format: k.format, ProfileID: k.profile, N: counts[k]})
		}
	}
	return out
}

// Describe is a one-line state summary, for logs and for the 2c-8 status
// routes to build on.
func (c *Channel) Describe() string {
	return fmt.Sprintf("channel %s state=%s clients=%d head=%d", c.id, c.State(), c.Clients(), c.ring.Head())
}
