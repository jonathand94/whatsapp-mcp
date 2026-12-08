// watchdog.go — notices when the WhatsApp socket has been down too long, and
// brings it back without putting the account at risk.
//
// The gap this first closed, from a real 24-hour outage on 2026-08-24: WhatsApp
// began rejecting the pinned whatsmeow version with `Client outdated (405)`.
// Every layer behaved correctly and the combination was silent.
//
//   - whatsmeow stopped retrying, because isRetryableConnectError excludes 405.
//     Retrying a version the server refuses is pointless.
//   - No LoggedOut event fired, because 405 is not a logged-out reason. The
//     device row survived, auth_state stayed "paired", and the ErrDeviceDeleted
//     recovery path never applied — correctly, nothing was deleted.
//   - The process stayed healthy: HTTP serving, database open, transcript
//     backfiller ticking every 15 minutes. A process supervisor sees nothing
//     wrong, because nothing about the PROCESS is wrong.
//
// The 2026-12-07 outage (the same 405, 14 hours) showed what the first version
// still missed. It made 32 attempts and logged each as "attempt N" with no
// outcome at all: Reconnect returns as soon as the handshake is done, and the
// refusal arrives after it, so a refused attempt looked like a successful one.
// The reason was only in whatsmeow's log, and /api/status could not say it.
//
// So the watchdog now:
//
//  1. Checks every attempt. After Reconnect returns, it waits up to a minute
//     for events.Connected, and otherwise logs the attempt as refused with the
//     reason connection_events.go recorded.
//
//  2. Acts on that reason (decideWatchdog, a pure function the tests pin):
//     - a session revoked, or taken over by another client: no attempts at
//       all. Two clients fighting over one session is the abuse signal that
//       costs accounts, and pairing again is a person's job.
//     - a temporary ban: no attempt until it ends, or at all when WhatsApp did
//       not say when. Retrying during a ban can extend it.
//     - any other refusal (a 405, a connect failure for a reason whatsmeow
//       does not know, any other permanent disconnect): attempts on the usual
//       schedule. After a 405 each one can pick up a later WhatsApp Web
//       version (waversion.go).
//     - anything else is transient, and only a transient outage is escalated:
//       after 30 minutes, attempts drop the socket and dial a fresh one rather
//       than call Reconnect, and after 4 hours, as a last resort, the process
//       exits so the supervisor starts a fresh one. That takes
//       WHATSAPP_WATCHDOG_RESTART=true, which the units the autostart
//       installer writes set, because they start the bridge again; without
//       it attempts go on with a fresh socket. An outage in which
//       WhatsApp refused the client at any point is never escalated, even once
//       a later attempt fails for another reason: no new socket or process
//       fixes a refusal.
//     Whatever the reason, while whatsmeow holds an open socket that the
//     bridge does not count as connected, an attempt is a full reset, because
//     Reconnect does nothing with an open socket.
//
//  3. Checks the flag it reads. A bridge that counts itself connected while
//     whatsmeow has no live session — a keepalive-forced or a 515 "restart
//     required" reconnect that keeps failing closes the socket with no event at
//     all — is marked down after two minutes, instead of never.
//
// Two limits are deliberate and unchanged in spirit:
//
//   - Short disconnects heal by themselves within seconds (the 2026-08-24 log
//     has four that recovered inside two seconds). Nothing here acts before two
//     minutes, and the process restart only after four hours of a transient
//     outage. The outage clock starts no earlier than the process does, so
//     four hours is also the least time between two such restarts.
//
//   - The watchdog's attempts stay rate-limited and stretch out over time: six
//     in the first half hour, then two an hour indefinitely, about 50 a day.
//     An earlier review of the supervisor flagged that ~109k auth attempts per
//     week from one device risks an account-level block, which would be far
//     worse than the outage being fixed. A full reset takes the place of an
//     attempt. A restart does not quite: the new process connects as it starts
//     and begins the schedule again, so a transient outage that lasts all day
//     comes to about 75 attempts a day with restarts on.

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"go.mau.fi/whatsmeow"
)

const (
	// How often the loop wakes. Cheap: a mutex read and a clock comparison.
	watchdogTick = 30 * time.Second

	// Nothing is reported below this. Comfortably above the observed
	// self-healing disconnects, which recovered in ~2s, so ordinary churn stays
	// out of the log entirely.
	watchdogGrace = 2 * time.Minute

	// watchdogConfirmWait is how long an attempt gets to produce
	// events.Connected before it is logged as refused.
	watchdogConfirmWait = time.Minute

	// watchdogFullResetAfter: past this much of a transient outage, attempts
	// drop the socket and dial a fresh one instead of calling Reconnect.
	watchdogFullResetAfter = 30 * time.Minute

	// watchdogRestartAfter: past this much of a transient outage, the process
	// exits so the supervisor starts a fresh one. The outage clock starts no
	// earlier than the process, so this is also the least time between two
	// such restarts.
	watchdogRestartAfter = 4 * time.Hour

	// watchdogBanMargin is added to the end WhatsApp announced for a
	// temporary ban before the first attempt after it.
	watchdogBanMargin = 5 * time.Minute
)

// nextNudgeDelay is how long to wait after the previous reconnect attempt
// before making another, given how many have already been made in this outage.
//
// Split out as a pure function so the escalation is testable without a clock,
// a client, or a network: the schedule is the part worth pinning, and the rest
// of the loop is plumbing around it.
func nextNudgeDelay(nudges int) time.Duration {
	switch {
	case nudges < 6:
		// The first half hour, when a transient failure is most likely to clear
		// on its own — a DNS blip, a TLS handshake timeout, a laptop resuming
		// from sleep. Attempts here are the ones that actually recover things.
		return 5 * time.Minute
	default:
		// Past that, the cause is probably structural (a rejected client
		// version, revoked credentials, no route to WhatsApp at all) and no
		// amount of retrying will fix it. Keep going anyway — recovery is still
		// possible and each attempt refreshes the reason in the log — but at a
		// rate that could run for months without being a problem.
		return 30 * time.Minute
	}
}

// watchdogAction is what one tick of the watchdog does.
type watchdogAction int

const (
	watchdogWait      watchdogAction = iota // not yet: in the grace period, or too soon after the last attempt
	watchdogHold                            // not by itself: the reason forbids retrying (for now)
	watchdogReconnect                       // the usual attempt: Reconnect
	watchdogFullReset                       // drop the socket, then dial a fresh one
	watchdogRestart                         // last resort: exit so the supervisor starts a fresh process
)

func (a watchdogAction) String() string {
	switch a {
	case watchdogWait:
		return "wait"
	case watchdogHold:
		return "hold"
	case watchdogReconnect:
		return "plain reconnect"
	case watchdogFullReset:
		return "full reset"
	case watchdogRestart:
		return "process restart"
	default:
		return fmt.Sprintf("watchdogAction(%d)", int(a))
	}
}

// watchdogInput is everything decideWatchdog looks at.
type watchdogInput struct {
	down       time.Duration // how long the socket has been down
	sinceNudge time.Duration // since the previous attempt in this outage; negative when none yet
	nudges     int           // attempts made in this outage
	reason     dropKind      // the last recorded reason
	refused    bool          // WhatsApp refused the client at some point in this outage
	banEnds    bool          // a temporary ban whose end WhatsApp announced
	banLeft    time.Duration // until that end plus watchdogBanMargin; <= 0 once past
	stuck      bool          // whatsmeow holds an open socket while the bridge counts itself down: Reconnect is a no-op
}

// decideWatchdog is the watchdog's whole policy: what to do about an outage,
// given how long it has lasted, how it has been handled so far, and why it
// happened.
func decideWatchdog(in watchdogInput) watchdogAction {
	if in.down < watchdogGrace {
		return watchdogWait
	}
	class := classifyDrop(in.reason)
	switch class {
	case dropClassStop:
		return watchdogHold
	case dropClassBanned:
		if !in.banEnds || in.banLeft > 0 {
			return watchdogHold
		}
	}
	if in.sinceNudge >= 0 && in.sinceNudge < nextNudgeDelay(in.nudges) {
		return watchdogWait
	}
	transient := class == dropClassTransient && !in.refused
	switch {
	case transient && in.down >= watchdogRestartAfter:
		return watchdogRestart
	case in.stuck, transient && in.down >= watchdogFullResetAfter:
		return watchdogFullReset
	default:
		return watchdogReconnect
	}
}

// RunDisconnectionWatchdog blocks until ctx ends. main runs it in a goroutine.
func (b *Bridge) RunDisconnectionWatchdog(ctx context.Context) {
	ticker := time.NewTicker(watchdogTick)
	defer ticker.Stop()

	var (
		nudges     int
		lastNudge  time.Time
		held       dropReason // the hold already logged, so it is said once
		staleSince time.Time  // since when the flag said connected while whatsmeow had no live session
	)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		down := b.DisconnectedFor()
		if down == 0 {
			// Connected, or never connected in the first place. Reset so the
			// next outage starts from the fast end of the schedule rather than
			// inheriting the previous one's backoff.
			nudges, lastNudge, held = 0, time.Time{}, dropReason{}
			staleSince = b.checkFlagAgainstSession(staleSince)
			continue
		}
		staleSince = time.Time{}

		// Only nudge a bridge that HAS a device identity. Without one the right
		// path is pairing (loginLoop), not reconnection, and calling Connect here
		// would fight it for the socket.
		//
		// Keyed on the identity itself, NOT on the `authenticated` flag. That
		// flag is only true once a connection has already succeeded, so gating on
		// it made the watchdog useless in the one case it most needed to act: a
		// bridge that has valid credentials but has never managed to connect at
		// all. On 2026-08-28 that is precisely what happened — startup raced DNS,
		// the first connect failed, and the watchdog then skipped the bridge for
		// the next 50 minutes because a flag that only a successful connection
		// can set had never been set.
		if !b.HasDeviceIdentity() {
			continue
		}

		drop, refusal := b.outage()
		in := watchdogInput{
			down:       down,
			sinceNudge: -1,
			nudges:     nudges,
			reason:     drop.Kind,
			refused:    refusal != "",
			stuck:      b.socketOpen(),
		}
		if !lastNudge.IsZero() {
			in.sinceNudge = time.Since(lastNudge)
		}
		if !drop.Until.IsZero() {
			in.banEnds = true
			in.banLeft = time.Until(drop.Until.Add(watchdogBanMargin))
		}

		action := decideWatchdog(in)
		if action == watchdogRestart && !b.restartAllowed() {
			// Nothing would start the bridge again: keep trying instead.
			action = watchdogFullReset
		}
		switch action {
		case watchdogWait:
			continue
		case watchdogHold:
			if held.Kind != drop.Kind || !held.At.Equal(drop.At) {
				held = drop
				log.Printf("WATCHDOG: WhatsApp socket has been down for %s; not reconnecting by itself: %s",
					down.Round(time.Second), drop)
			}
			continue
		}

		nudges++
		lastNudge = time.Now()
		log.Printf("WATCHDOG: WhatsApp socket has been down for %s (attempt %d to reconnect, %s; last reason: %s)",
			down.Round(time.Second), nudges, action, drop)

		var err error
		switch action {
		case watchdogRestart:
			log.Printf("WATCHDOG: still down after %s of failures that should have cleared by themselves; exiting so the supervisor starts a fresh process (at most once every %s)",
				down.Round(time.Second), watchdogRestartAfter)
			b.requestFatalShutdown()
			return
		case watchdogFullReset:
			err = b.resetConnection()
		default:
			// Reconnect, not Connect: it is idempotent, it re-checks IsConnected
			// first, and it takes the paired branch for a device that still exists.
			_, err = b.Reconnect(ctx)
		}
		if attemptFailed(err) {
			b.recordDrop(dropReason{Kind: dropConnectError, Detail: err.Error()})
			log.Printf("WATCHDOG: reconnect attempt %d failed: %v", nudges, err)
			continue
		}
		if b.waitConnected(ctx, watchdogConfirmWait) {
			log.Printf("WATCHDOG: reconnected after %s and %d attempt(s)", down.Round(time.Second), nudges)
			continue
		}
		if ctx.Err() != nil {
			return
		}
		log.Printf("WATCHDOG: attempt %d brought no connection within %s; last reason: %s",
			nudges, watchdogConfirmWait, b.LastDrop())
	}
}

// restartAllowed reports whether the watchdog may exit the process for its
// supervisor to restart (WHATSAPP_WATCHDOG_RESTART: off by default, on in the
// units the autostart installer writes).
func (b *Bridge) restartAllowed() bool {
	return b.cfg != nil && b.cfg.WatchdogRestart
}

// waitConnected reports whether the bridge is connected within d, watching
// the flag events.Connected sets.
func (b *Bridge) waitConnected(ctx context.Context, d time.Duration) bool {
	deadline := time.NewTimer(d)
	defer deadline.Stop()
	poll := time.NewTicker(time.Second)
	defer poll.Stop()
	for !b.IsConnected() {
		select {
		case <-ctx.Done():
			return false
		case <-deadline.C:
			return b.IsConnected()
		case <-poll.C:
		}
	}
	return true
}

// attemptFailed reports whether a reconnect attempt failed. A socket another
// path opened in the meantime (whatsmeow's own loop, the 405 recovery, POST
// /api/auth/reconnect) is not a failure: there was nothing left to do.
func attemptFailed(err error) bool {
	return err != nil && !errors.Is(err, whatsmeow.ErrAlreadyConnected)
}

// resetConnection closes the socket whatsmeow holds, if any, and dials a fresh
// one. Reconnect cannot do the first part: it dials only when whatsmeow
// reports no socket, so a socket left open after WhatsApp ended the session
// stays that way for good.
//
// The socket is closed only when there is one. Disconnect marks the
// disconnect as expected, which also ends the reconnect loop whatsmeow runs by
// itself after a remote close, and a Connect that fails while the network is
// still down starts no new loop. Without a socket, Connect dials anyway.
func (b *Bridge) resetConnection() error {
	if b.client.Store.ID == nil {
		return errors.New("no device identity: pairing, not reconnecting, is the way back")
	}
	if b.client.IsConnected() {
		b.client.Disconnect()
	}
	// whatsmeow's own reconnect loop may dial between the two calls; a socket
	// it opened is as fresh as one dialed here.
	if err := b.client.Connect(); attemptFailed(err) {
		return fmt.Errorf("connect after a full reset: %w", err)
	}
	b.setAuthState(AuthStatePaired)
	return nil
}

// sessionLive reports whether whatsmeow has an open socket with a logged-in
// session. Unknown (true) without a client, as in tests. whatsmeow clears
// IsLoggedIn only on a stream error, so this mostly checks for the socket.
func (b *Bridge) sessionLive() bool {
	return b.client == nil || (b.client.IsConnected() && b.client.IsLoggedIn())
}

// socketOpen reports whether whatsmeow holds an open socket. The watchdog asks
// only while the bridge counts itself down, and then an open socket is one
// Reconnect will not touch: a session WhatsApp ended without closing it, or a
// handshake that has not finished. IsLoggedIn cannot tell these apart from a
// live session, because whatsmeow sets it false only on a stream error and
// leaves it true after every other disconnect.
func (b *Bridge) socketOpen() bool {
	return b.client != nil && b.client.IsConnected()
}

// checkFlagAgainstSession marks the bridge down once it has counted itself
// connected for watchdogGrace while whatsmeow had no live session. Both a
// keepalive-forced reconnect and a 515 "restart required" close the socket
// with a manual Disconnect, which sends no event; if the reconnect after it
// keeps failing, the flag would claim a live connection forever. It returns
// the new value of since.
func (b *Bridge) checkFlagAgainstSession(since time.Time) time.Time {
	b.mu.RLock()
	claimed := b.connected
	b.mu.RUnlock()
	if !claimed || b.sessionLive() {
		return time.Time{}
	}
	now := time.Now()
	if since.IsZero() {
		return now
	}
	if now.Sub(since) < watchdogGrace {
		return since
	}
	b.noteDrop(dropReason{
		Kind:   dropSessionLost,
		Detail: fmt.Sprintf("the bridge counted itself connected, but whatsmeow had no live session for %s", now.Sub(since).Round(time.Second)),
		At:     since,
	})
	return time.Time{}
}
