package server

import (
	"context"
	"time"

	"capy2api/internal/realtime"
	"capy2api/internal/store"
)

func (s *Server) realtimePersistent() bool {
	if s.cfg.Realtime.Persistent == nil {
		return true
	}
	return *s.cfg.Realtime.Persistent
}

// realtimeHub returns the shared per-account realtime hub, creating it lazily.
func (s *Server) realtimeHub(acc *store.Account) *realtime.Hub {
	if acc == nil || s.cfg.Realtime.URL == "" {
		return nil
	}
	s.rtMu.Lock()
	defer s.rtMu.Unlock()
	if s.rtHubs == nil {
		s.rtHubs = map[string]*realtime.Hub{}
	}
	if h := s.rtHubs[acc.UID]; h != nil {
		return h
	}
	h := realtime.NewHub(s.cfg.Realtime.URL, func(ctx context.Context) (string, error) {
		return s.auth.SessionJWT(ctx, acc.UID, acc.SessionID, acc.ClientJWT)
	})
	h.SetUnsubscribeDelay(s.cfg.Realtime.UnsubscribeDelay.Std())
	h.StartKeepalive(s.cfg.Realtime.KeepaliveInterval.Std())
	h.SetOnSlowDrop(func() { s.realtimeSlowDrops.Add(1) })
	h.SetCallbacks(realtime.HubCallbacks{
		OnSubscribeRetry:   func() { s.realtimeSubscribeRetries.Add(1) },
		OnSubscribeTimeout: func() { s.realtimeSubscribeTimeouts.Add(1) },
		OnUnsubscribe: func(err error) {
			s.realtimeUnsubscribes.Add(1)
			if err != nil {
				s.realtimeUnsubscribeErrors.Add(1)
			}
		},
		OnLimitReject: func() { s.realtimeLimitRejects.Add(1) },
	})
	s.rtHubs[acc.UID] = h
	return h
}

// StartRealtimeKeepalive creates one hub per account at startup and keeps each
// socket warm (see realtime.Hub.StartKeepalive), so the first turn after an
// idle period does not pay for token fetch plus a WebSocket dial. Accounts
// added later are picked up by the periodic sweep.
func (s *Server) StartRealtimeKeepalive(ctx context.Context) {
	if !s.cfg.Realtime.Enabled || !s.realtimePersistent() {
		return
	}
	interval := s.cfg.Realtime.KeepaliveInterval.Std()
	if interval <= 0 {
		return
	}
	ensure := func() {
		for _, acc := range s.pool.Accounts() {
			if acc == nil || acc.SessionID == "" || acc.ClientJWT == "" {
				continue
			}
			if h := s.realtimeHub(acc); h != nil {
				h.StartKeepalive(interval)
			}
		}
	}
	ensure()
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				ensure()
			}
		}
	}()
}

// realtimeHubStats reports persistent hub state for status/metrics.
func (s *Server) realtimeHubStats() map[string]realtime.HubStats {
	s.rtMu.Lock()
	defer s.rtMu.Unlock()
	out := make(map[string]realtime.HubStats, len(s.rtHubs))
	for uid, h := range s.rtHubs {
		out[uid] = h.Stats()
	}
	return out
}
