// waversion.go — keeps the WhatsApp Web version the bridge announces current.
//
// WhatsApp refuses a client that announces a WhatsApp Web version it has
// retired, with `Client outdated (405)`. The announced version is a constant
// compiled into the pinned whatsmeow, so the bridge goes stale on a calendar,
// not because anything changed here: on 2026-08-24 and again on 2026-12-07 a
// pin three to four months old was refused, and both times the bridge stayed
// down until a new binary was installed. whatsmeow does not retry a 405, and
// neither a reconnect nor a restart helps, because both announce the same
// number again.
//
// whatsmeow already has what it takes to fix that without a new pin:
// GetLatestVersion reads the version the live web.whatsapp.com page carries,
// and store.SetWAVersion makes the next connection announce it. Only the number
// changes; the protocol code is still the pinned one. That is enough while
// WhatsApp is only retiring old version numbers, which is what both outages
// were. If WhatsApp ever refuses the newest number too, the log says so in
// those words, and that case needs a whatsmeow upgrade instead
// (docs/TROUBLESHOOTING.md).
//
// The page is read before the first connection and again after a 405: at most
// once an hour after a read that worked, every ten minutes while reads fail.
// A refusal that a new number cannot fix therefore never turns into a loop of
// requests, or of connection attempts.

package main

import (
	"context"
	"log"
	"net/http"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
)

const (
	// waVersionCheckInterval is the least time between two reads of
	// web.whatsapp.com once a read has worked. WhatsApp retires versions
	// months apart, so an hour loses nothing and keeps this to a couple of
	// plain GETs an hour even through a refusal that never clears.
	waVersionCheckInterval = time.Hour

	// waVersionRetryAfterFailure is the least time between reads while they
	// fail. Shorter than the hour because the usual failure is the network not
	// being up yet when the bridge starts (a power cut, a nightly reboot), and
	// the hour would then keep a refused bridge down that long for nothing.
	waVersionRetryAfterFailure = 10 * time.Minute

	// waVersionFetchTimeout bounds one read: a page that never answers must
	// not hold up the first connection for long.
	waVersionFetchTimeout = 20 * time.Second

	// waVersionReconnectDelay gives whatsmeow time to finish closing the
	// refused socket before the one reconnect made with a newer version.
	waVersionReconnectDelay = 5 * time.Second
)

// waVersionOutcome is what one refresh did.
type waVersionOutcome int

const (
	waVersionSkipped   waVersionOutcome = iota // read too recently; nothing done
	waVersionFailed                            // the page could not be read
	waVersionUnchanged                         // read; nothing later than what is announced
	waVersionUpdated                           // read; a later version is announced from now on
)

// newerWAVersion reports whether latest is a later WhatsApp Web version than
// current. Only a later one is adopted: an equal or older number cannot fix a
// refusal, and a page that briefly serves an older build must not roll the
// client back.
func newerWAVersion(current, latest store.WAVersionContainer) bool {
	if latest.IsZero() {
		return false
	}
	for i := range current {
		if latest[i] != current[i] {
			return latest[i] > current[i]
		}
	}
	return false
}

// waVersionCheckDue reports whether web.whatsapp.com may be read again, given
// when it was last read and whether that read worked.
func waVersionCheckDue(last time.Time, lastOK bool, now time.Time) bool {
	if last.IsZero() {
		return true
	}
	wait := waVersionCheckInterval
	if !lastOK {
		wait = waVersionRetryAfterFailure
	}
	return now.Sub(last) >= wait
}

// waVersionSource reads the current WhatsApp Web version and switches the
// client to it. fetch, get and set are whatsmeow's, and now is the clock; all
// four are swapped out in tests.
type waVersionSource struct {
	fetch func(ctx context.Context) (*store.WAVersionContainer, error)
	get   func() store.WAVersionContainer
	set   func(store.WAVersionContainer)
	now   func() time.Time

	mu         sync.Mutex
	last       time.Time                // when the page was last read, worked or not
	lastOK     bool                     // whether that read worked
	lastLatest store.WAVersionContainer // what the last read that worked found
}

func newWAVersionSource() *waVersionSource {
	httpClient := &http.Client{Timeout: waVersionFetchTimeout}
	return &waVersionSource{
		fetch: func(ctx context.Context) (*store.WAVersionContainer, error) {
			return whatsmeow.GetLatestVersion(ctx, httpClient)
		},
		get: store.GetWAVersion,
		set: store.SetWAVersion,
		now: time.Now,
	}
}

// refresh reads the current WhatsApp Web version and, when it is later than
// the one the client announces, switches to it. why only goes into the log.
func (s *waVersionSource) refresh(ctx context.Context, why string) waVersionOutcome {
	s.mu.Lock()
	now := s.now()
	if !waVersionCheckDue(s.last, s.lastOK, now) {
		ago := now.Sub(s.last).Round(time.Second)
		s.mu.Unlock()
		log.Printf("WA version: not reading web.whatsapp.com again yet (%s); last read %s ago", why, ago)
		return waVersionSkipped
	}
	// Claimed before the read, so a caller that arrives during it is told to
	// wait instead of sending a second request.
	s.last, s.lastOK = now, false
	s.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, waVersionFetchTimeout)
	defer cancel()
	current := s.get()
	latest, err := s.fetch(ctx)
	if err == nil && latest == nil {
		err = errNoVersion
	}
	if err != nil {
		log.Printf("WA version: could not read the current version from web.whatsapp.com (%s): %v; still announcing %s", why, err, current)
		return waVersionFailed
	}

	s.mu.Lock()
	s.lastOK = true
	s.lastLatest = *latest
	s.mu.Unlock()

	if !newerWAVersion(current, *latest) {
		log.Printf("WA version: announcing %s; web.whatsapp.com serves %s (%s)", current, *latest, why)
		return waVersionUnchanged
	}
	s.set(*latest)
	log.Printf("WA version: now announcing %s instead of %s (%s)", *latest, current, why)
	return waVersionUpdated
}

// announcingLatest reports whether the client already announces the newest
// version the last read found. After a 405 that means a new number will not
// help. False while the last read failed or is still under way: what an
// earlier read found may be hours old by then.
func (s *waVersionSource) announcingLatest() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastOK && !s.lastLatest.IsZero() && !newerWAVersion(s.get(), s.lastLatest)
}

type waVersionError string

func (e waVersionError) Error() string { return string(e) }

const errNoVersion = waVersionError("no version in the answer")

// RefreshWAVersion is the startup call: announce the newest WhatsApp Web
// version before the first connection, so a stale pin does not cost a refused
// connection, and an outage, on every start.
func (b *Bridge) RefreshWAVersion(ctx context.Context, why string) {
	if b.waVersion != nil {
		b.waVersion.refresh(ctx, why)
	}
}

// recoverFromClientOutdated runs after WhatsApp refused the client with a 405.
// whatsmeow does not retry that, so when a later version turns up this makes
// ONE reconnect attempt with it at once, instead of leaving the bridge down
// until the watchdog's next attempt. It cannot loop: a version is only adopted
// when it is later than the one announced, and the page is read at most once
// an hour.
func (b *Bridge) recoverFromClientOutdated(ctx context.Context) {
	if b.waVersion == nil {
		return
	}
	switch b.waVersion.refresh(ctx, "after a client-outdated (405) refusal") {
	case waVersionUpdated:
	case waVersionFailed:
		return
	default:
		if b.waVersion.announcingLatest() {
			log.Printf("WA version: WhatsApp refused %s, the newest version web.whatsapp.com serves; a new version number cannot fix this, whatsmeow needs an upgrade (docs/TROUBLESHOOTING.md)", b.waVersion.get())
		}
		return
	}

	select {
	case <-ctx.Done():
		return
	case <-time.After(waVersionReconnectDelay):
	}
	if _, err := b.Reconnect(ctx); err != nil {
		log.Printf("WA version: reconnecting with the new version failed: %v (the watchdog keeps trying)", err)
		return
	}
	log.Println("WA version: reconnecting with the new version")
}
