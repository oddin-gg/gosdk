package gosdk

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/oddin-gg/gosdk/internal/recovery"
	"github.com/oddin-gg/gosdk/types"
)

// freezeProbeSession is a subscription session whose abrupt close records
// whether the client's recovery manager had already been closed at that moment.
type freezeProbeSession struct {
	drainFakeSession
	rmgr          func() *recovery.Manager
	frozenAtAbort atomic.Int32 // 0 not called, 1 manager closed, 2 manager still running
}

func (f *freezeProbeSession) Close(ctx context.Context) {
	bctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if errors.Is(f.rmgr().Barrier(bctx), recovery.ErrManagerClosed) {
		f.frozenAtAbort.Store(1)
	} else {
		f.frozenAtAbort.Store(2)
	}
}

// TestClient_Close_FreezesTheResumePointBeforeItAbortsTheSubscriptions pins the
// order Client.Close documents: the recovery manager, which owns the resume
// point, is closed before any subscription is aborted, so a subscription that
// lags cannot move the point forward as it leaves.
func TestClient_Close_FreezesTheResumePointBeforeItAbortsTheSubscriptions(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		switch {
		case strings.Contains(r.URL.Path, "/users/whoami"):
			_, _ = io.WriteString(w, whoAmIBody)
		case strings.Contains(r.URL.Path, "/descriptions/producers"):
			_, _ = io.WriteString(w, `<producers response_code="OK"><producer id="1" name="live" description="Live" active="true" api_url="https://x" scope="live" stateful_recovery_window_in_minutes="60"/></producers>`)
		default:
			http.Error(w, "unexpected", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := NewConfig("t", types.IntegrationEnvironment,
		WithAPIHost("api.example.test"),
		WithHTTPClient(newTestHTTPClient(srv)),
		WithShutdownTimeout(2*time.Second),
	)
	bootCtx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	c, err := New(bootCtx, cfg)
	cancel()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := c.producerManager.Open(t.Context()); err != nil {
		t.Fatalf("producer manager open: %v", err)
	}
	rmgr := c.recoveryManager.Load()
	if _, err := rmgr.Open(t.Context()); err != nil {
		t.Fatalf("recovery manager open: %v", err)
	}
	// Open: the barrier is served, so a closed answer below means Close froze it.
	if err := rmgr.Barrier(t.Context()); err != nil {
		t.Fatalf("barrier on an open manager: %v", err)
	}

	probe := &freezeProbeSession{drainFakeSession: *newDrainFakeSession(), rmgr: c.recoveryManager.Load}
	sub := newDrainTestSubscription(&probe.drainFakeSession, 0, time.Second)
	sub.underlying = probe
	c.subsMu.Lock()
	c.subs[uuid.New()] = sub
	c.subsMu.Unlock()

	closeCtx, cancelClose := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelClose()
	if err := c.Close(closeCtx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	switch probe.frozenAtAbort.Load() {
	case 0:
		t.Fatal("Close never aborted the subscription")
	case 2:
		t.Fatal("Close aborted the subscription before it froze the resume point")
	}
}
