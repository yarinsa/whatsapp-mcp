package main

import (
	"context"
	"errors"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
)

// App-state patches that can't be sent because our copy of the collection is
// corrupted wait here until the phone sends a recovery copy. Asking the phone
// is a peer message it only answers while WhatsApp is open on it, so we ask
// at most once an hour per collection and apply the queue whenever it answers.

// errQueued means the patch was queued until the phone answers a recovery request.
var errQueued = errors.New("queued until the phone sends a recovery copy (open WhatsApp on it)")

const (
	recoveryQuickWait = 8 * time.Second
	recoveryInterval  = time.Hour
	maxQueuedPatches  = 200
)

type appStateQueue struct {
	mu      sync.Mutex
	pending map[appstate.WAPatchName][]appstate.PatchInfo
	asked   map[appstate.WAPatchName]time.Time
}

var stateQueue = &appStateQueue{
	pending: map[appstate.WAPatchName][]appstate.PatchInfo{},
	asked:   map[appstate.WAPatchName]time.Time{},
}

func (q *appStateQueue) push(patch appstate.PatchInfo) {
	q.mu.Lock()
	defer q.mu.Unlock()
	p := append(q.pending[patch.Type], patch)
	if len(p) > maxQueuedPatches {
		p = p[len(p)-maxQueuedPatches:]
	}
	q.pending[patch.Type] = p
}

// Pending reports queued patch counts, for /api/health.
func (q *appStateQueue) Pending() map[string]int {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := map[string]int{}
	for k, v := range q.pending {
		if len(v) > 0 {
			out[string(k)] = len(v)
		}
	}
	return out
}

// sendAppStateRetry sends an app-state patch. If our copy of the collection
// diverged from the server's it resyncs incrementally and retries once; if
// the collection is corrupted, it asks the phone for a recovery copy and
// queues the patch (errQueued) unless the phone answers within a few seconds.
func (rs *ReadState) sendAppStateRetry(ctx context.Context, patch appstate.PatchInfo) error {
	q := stateQueue
	q.mu.Lock()
	broken := len(q.pending[patch.Type]) > 0
	q.mu.Unlock()
	if broken {
		// Already waiting on the phone: don't hit the server with a doomed send.
		q.push(patch)
		rs.askRecovery(ctx, patch.Type)
		return errQueued
	}

	err := rs.client.SendAppState(ctx, patch)
	if err == nil || !appStateOutOfSync(err) {
		return err
	}
	rs.log.Warnf("App state %s out of sync (%v); resyncing", patch.Type, err)
	// Incremental first: a full resync deletes our stored copy before fetching.
	ferr := rs.client.FetchAppState(ctx, patch.Type, false, false)
	if ferr == nil {
		if err = rs.client.SendAppState(ctx, patch); err == nil || !appStateOutOfSync(err) {
			return err
		}
		ferr = err
	}
	rs.log.Warnf("Resync of %s failed (%v); asking the phone for a recovery copy", patch.Type, ferr)
	if rs.waitRecovery(ctx, patch.Type, recoveryQuickWait) {
		return rs.client.SendAppState(ctx, patch)
	}
	q.push(patch)
	return errQueued
}

// askRecovery sends a recovery request for the collection unless one went out
// within recoveryInterval. It reports whether a request was sent.
func (rs *ReadState) askRecovery(ctx context.Context, name appstate.WAPatchName) bool {
	q := stateQueue
	q.mu.Lock()
	if time.Since(q.asked[name]) < recoveryInterval {
		q.mu.Unlock()
		return false
	}
	q.asked[name] = time.Now()
	q.mu.Unlock()
	if _, err := rs.client.SendPeerMessage(ctx, whatsmeow.BuildAppStateRecoveryRequest(name)); err != nil {
		rs.log.Warnf("Recovery request for %s failed: %v", name, err)
		q.mu.Lock()
		delete(q.asked, name)
		q.mu.Unlock()
		return false
	}
	rs.log.Infof("Asked the phone for a recovery copy of %s", name)
	return true
}

// waitRecovery asks for a recovery copy and waits up to wait for the stored
// version to move, which is how we see whatsmeow applied the phone's answer.
func (rs *ReadState) waitRecovery(ctx context.Context, name appstate.WAPatchName, wait time.Duration) bool {
	before, _, err := rs.client.Store.AppState.GetAppStateVersion(ctx, string(name))
	if err != nil || !rs.askRecovery(ctx, name) {
		return false
	}
	deadline := time.After(wait)
	for {
		select {
		case <-ctx.Done():
			return false
		case <-deadline:
			return false
		case <-time.After(500 * time.Millisecond):
		}
		if v, _, err := rs.client.Store.AppState.GetAppStateVersion(ctx, string(name)); err == nil && v > before {
			rs.log.Infof("Recovered app state %s at version %d", name, v)
			return true
		}
	}
}

// flushQueued sends the patches queued for a collection, after the phone's
// recovery copy (or any successful sync of it) arrived.
func (rs *ReadState) flushQueued(name appstate.WAPatchName) {
	q := stateQueue
	q.mu.Lock()
	patches := q.pending[name]
	delete(q.pending, name)
	q.mu.Unlock()
	if len(patches) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	sent := 0
	for i, p := range patches {
		if err := rs.client.SendAppState(ctx, p); err != nil {
			rs.log.Warnf("Queued %s patch failed after recovery: %v; keeping %d queued", name, err, len(patches)-i)
			q.mu.Lock()
			q.pending[name] = append(patches[i:], q.pending[name]...)
			q.mu.Unlock()
			break
		}
		sent++
	}
	rs.log.Infof("Sent %d queued %s patches", sent, name)
}
