package server

import (
	"context"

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
	if h := s.rtHubs[acc.UID]; h != nil {
		return h
	}
	h := realtime.NewHub(s.cfg.Realtime.URL, func(ctx context.Context) (string, error) {
		return s.auth.SessionJWT(ctx, acc.UID, acc.SessionID, acc.ClientJWT)
	})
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
