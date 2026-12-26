package server

import (
	"crypto/sha256"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"

	"capy2api/internal/reqlog"
)

// metricsAccountLabel returns a stable, non-reversible label for an account UID
// in metrics and unprivileged status responses.
func metricsAccountLabel(uid string) string {
	if uid == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(uid))
	return fmt.Sprintf("acct-%x", sum[:6])
}

func (s *Server) statusSnapshot() map[string]any {
	return s.buildStatusSnapshot(false)
}

// adminStatusSnapshot is the /status payload: same operational counters as
// the panel overview, but account identifiers and profile fields are redacted.
func (s *Server) adminStatusSnapshot() map[string]any {
	return s.buildStatusSnapshot(true)
}

func (s *Server) buildStatusSnapshot(redact bool) map[string]any {
	healthy, online, known := s.pool.DeviceCounts()
	keysInfo := s.keys.stats()
	accounts := s.pool.Snap()
	if redact {
		for i := range accounts {
			accounts[i].UID = metricsAccountLabel(accounts[i].UID)
			accounts[i].Email = ""
			accounts[i].Name = ""
			accounts[i].Org = ""
		}
	}
	hubs := s.realtimeHubStats()
	if redact {
		masked := make(map[string]any, len(hubs))
		for uid, st := range hubs {
			masked[metricsAccountLabel(uid)] = st
		}
		hubsAny := masked
		out := s.baseStatusSnapshot(healthy, online, known, accounts, keysInfo, hubsAny, redact)
		return out
	}
	return s.baseStatusSnapshot(healthy, online, known, accounts, keysInfo, hubs, redact)
}

func (s *Server) baseStatusSnapshot(healthy, online, known int, accounts any, keysInfo []KeyInfo, hubs any, redact bool) map[string]any {
	out := map[string]any{
		"accounts": accounts,
		"pool": map[string]any{
			"loaded":        s.pool.Count(),
			"healthy":       healthy,
			"device_online": online,
			"device_known":  known,
			"queue":         s.pool.Stats(),
		},
		"sticky":               s.sess.Stats(),
		"cache":                s.cacheStatsSnapshot(),
		"cache_generation":     s.promptGeneration(),
		"system_change_action": s.systemChangeAction(),
		"realtime_hubs":        hubs,
		"prewarm_jams_ready":   s.prewarmReadyCount(),
		"models":               s.models.status(),
		"keys":                 keysInfo,
		"rotations_total":      s.rotations.Load(),
		"stream_diagnostics": map[string]any{
			"divergences_total":                 s.streamDivergences.Load(),
			"single_block_turns":                s.streamSingleBlocks.Load(),
			"burst_turns":                       s.streamBurstTurns.Load(),
			"realtime_slow_drops_total":         s.realtimeSlowDrops.Load(),
			"realtime_resubscribes":             s.realtimeResubscribes.Load(),
			"realtime_subscribe_retries_total":  s.realtimeSubscribeRetries.Load(),
			"realtime_subscribe_timeouts_total": s.realtimeSubscribeTimeouts.Load(),
			"realtime_unsubscribes_total":       s.realtimeUnsubscribes.Load(),
			"realtime_unsubscribe_errors_total": s.realtimeUnsubscribeErrors.Load(),
			"realtime_limit_rejects_total":      s.realtimeLimitRejects.Load(),
			"cache_collector_skipped_total":     s.cacheCollectorDrops.Load(),
			"invalid_tool_calls_total":          s.invalidToolCalls.Load(),
		},
	}
	if redact {
		if models, ok := out["models"].(map[string]any); ok {
			if acc, ok := models["accounts"].(map[string]any); ok {
				masked := make(map[string]any, len(acc))
				for uid, v := range acc {
					masked[metricsAccountLabel(uid)] = v
				}
				models["accounts"] = masked
			}
		}
	}
	if s.tunnels != nil {
		out["tunnel"] = s.tunnels.Stats()
	}
	if s.reqLog != nil {
		snap := s.reqLog.Snapshot()
		if len(snap.ByKey) > 0 {
			// Join request outcomes onto the key list by name.
			merged := make([]KeyInfo, len(keysInfo))
			copy(merged, keysInfo)
			for i := range merged {
				if ks, ok := snap.ByKey[merged[i].Name]; ok {
					merged[i].Completed = ks.Requests
					merged[i].SuccessRate = math.Round(ks.SuccessRate*1000) / 1000
					merged[i].AvgDurationMs = ks.AvgDurationMs
				}
			}
			out["keys"] = merged
		}
		out["requests"] = map[string]any{
			"completed":             snap.Completed,
			"in_flight":             snap.InFlight,
			"succeeded":             snap.Succeeded,
			"failed":                snap.Failed,
			"success_rate":          snap.SuccessRate,
			"http_success_rate":     snap.HTTPSuccessRate,
			"avg_duration_ms":       snap.AvgDurationMs,
			"p50_duration_ms":       snap.DurationP50Ms,
			"p95_duration_ms":       snap.DurationP95Ms,
			"ttfb_p50_ms":           snap.TTFP50Ms,
			"ttfb_p95_ms":           snap.TTFP95Ms,
			"ttft_p50_ms":           snap.TTFTP50Ms,
			"ttft_p95_ms":           snap.TTFTP95Ms,
			"ttft_samples":          snap.TTFTSamples,
			"first_frame_p50_ms":    snap.FirstFrameP50Ms,
			"first_frame_p95_ms":    snap.FirstFrameP95Ms,
			"first_frame_samples":   snap.FirstFrameCount,
			"first_content_p50_ms":  snap.FirstContentP50,
			"first_content_p95_ms":  snap.FirstContentP95,
			"first_content_samples": snap.FirstContentSamples,
			"stream_turns":          snap.StreamTurns,
			"stream_burst_turns":    snap.StreamBurstTurns,
			"by_key":                snap.ByKey,
			"by_model":              snap.ByModel,
		}
	}
	return out
}

// StatusSnapshot is the exported form used by the panel overview.
func (s *Server) StatusSnapshot() map[string]any { return s.statusSnapshot() }

// handleHealthz is liveness plus a truth-telling readiness summary. It answers
// 200 whenever the process is up; `ok`/`ready` only turn true when at least one
// account can serve right now (not disabled, cooled down, or device-offline).
func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	healthy, online, known := s.pool.DeviceCounts()
	ready := healthy > 0
	writeJSON(w, http.StatusOK, map[string]any{
		"service":          "capy2api",
		"live":             true,
		"ready":            ready,
		"ok":               ready,
		"accounts":         s.pool.Count(),
		"healthy_accounts": healthy,
		"device_online":    online,
		"device_known":     known,
	})
}

// handleReadyz answers 200 only when at least one account can serve.
func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	healthy, online, known := s.pool.DeviceCounts()
	status := http.StatusOK
	ready := healthy > 0
	if !ready {
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, map[string]any{
		"ok":               ready,
		"healthy_accounts": healthy,
		"device_online":    online,
		"device_known":     known,
	})
}

// handleStatus returns the extended admin snapshot. Only the legacy master key
// may read it; named inference keys get 401.
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if !s.keys.isAdmin(r) {
		writeErr(w, http.StatusUnauthorized, "invalid_api_key", "invalid admin api key")
		return
	}
	writeJSON(w, http.StatusOK, s.adminStatusSnapshot())
}

// handleMetrics renders Prometheus text metrics for scraping. Admin key only.
func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if !s.keys.isAdmin(r) {
		writeErr(w, http.StatusUnauthorized, "invalid_api_key", "invalid admin api key")
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = w.Write([]byte(s.renderMetrics()))
}

func (s *Server) renderMetrics() string {
	var b strings.Builder
	healthy, _, _ := s.pool.DeviceCounts()
	q := s.pool.Stats()
	snap := s.pool.Snap()

	gauge := func(name, help string, v float64) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s gauge\n%s %g\n", name, help, name, name, v)
	}
	counter := func(name, help string, v uint64) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s counter\n%s %d\n", name, help, name, name, v)
	}
	familyGauge := func(name, help string) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s gauge\n", name, help, name)
	}
	familyCounter := func(name, help string) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s counter\n", name, help, name)
	}

	gauge("capy2api_accounts", "Loaded accounts.", float64(s.pool.Count()))
	gauge("capy2api_healthy_accounts", "Accounts that can serve right now.", float64(healthy))
	gauge("capy2api_queue_depth", "Callers waiting for a slot.", float64(q.QueueDepth))
	gauge("capy2api_queue_max", "Bounded queue capacity.", float64(q.QueueMax))
	gauge("capy2api_queue_wait_avg_ms", "Average queue wait in milliseconds.", q.QueueWaitAvgMs)
	counter("capy2api_queue_enqueued_total", "Callers that entered the queue.", q.QueueEnqueued)
	counter("capy2api_queue_timeouts_total", "Callers that timed out waiting.", q.QueueTimeouts)
	counter("capy2api_queue_full_total", "Callers rejected because the queue was full.", q.QueueFull)
	gauge("capy2api_sticky_wait_avg_ms", "Average bounded wait for a warm session's bound account.", q.StickyWaitAvgMs)
	counter("capy2api_sticky_wait_total", "Warm sessions that waited for their bound account.", q.StickyWaitCount)
	counter("capy2api_sticky_wait_timeouts_total", "Warm sessions whose bound-account wait expired.", q.StickyWaitTimeouts)
	counter("capy2api_sticky_wait_fallbacks_total", "Warm sessions that fell back to another account.", q.StickyWaitFallbacks)
	counter("capy2api_cache_affinity_lookups_total", "New sessions that looked up a prefix cache-affinity hint.", q.CacheAffinityLookups)
	counter("capy2api_cache_affinity_hits_total", "New sessions routed to their prefix-affine account.", q.CacheAffinityHits)
	affinityRate := 0.0
	if q.CacheAffinityLookups > 0 {
		affinityRate = float64(q.CacheAffinityHits) / float64(q.CacheAffinityLookups)
	}
	gauge("capy2api_cache_affinity_hit_rate", "Prefix cache-affinity routing hit rate.", affinityRate)
	counter("capy2api_rotations_total", "Account rotations during chat attempts.", s.rotations.Load())

	st := s.sess.Stats()
	gauge("capy2api_sticky_sessions", "Resident sticky sessions.", float64(st.Entries))
	gauge("capy2api_sticky_hit_rate", "Sticky session hit rate.", st.HitRate)
	counter("capy2api_sticky_evictions_total", "Sticky sessions evicted by LRU.", st.Evictions)

	cs := s.cacheStatsSnapshot()
	counter("capy2api_cache_turns_total", "Turns with observed prompt-cache accounting.", uint64(cs.Turns))
	gauge("capy2api_cache_hit_rate", "Observed cacheReadTokens/inputTokens ratio.", cs.CacheHitRate)
	counter("capy2api_cache_input_tokens_total", "Observed input tokens.", uint64(cs.InputTokens))
	counter("capy2api_cache_read_tokens_total", "Observed cache-read tokens.", uint64(cs.CacheReadTokens))
	gauge("capy2api_fresh_cache_hit_rate", "Fresh-jam first-turn cache hit rate.", cs.FreshCacheHitRate)
	counter("capy2api_fresh_cache_turns_total", "Fresh-jam first turns observed.", uint64(cs.FreshTurns))
	gauge("capy2api_context_used_tokens", "Latest observed context tokens.", float64(cs.ContextUsedTokens))
	gauge("capy2api_context_budget_tokens", "Latest observed context budget.", float64(cs.ContextBudgetTokens))
	counter("capy2api_context_warnings_total", "Turns over the context warning threshold.", uint64(cs.ContextWarnings))
	counter("capy2api_context_rotations_total", "Sessions scheduled for context-threshold rotation.", uint64(cs.ContextRotations))
	counter("capy2api_cache_collector_failures_total", "Post-turn cache metric collection failures.", cs.Failures)
	counter("capy2api_cache_collector_skipped_total", "Post-turn cache collectors skipped because the concurrency limit was saturated.", s.cacheCollectorDrops.Load())
	if len(cs.IdleBuckets) > 0 {
		familyGauge("capy2api_idle_cache_hit_rate", "Observed cache hit rate by idle gap before the turn.")
		buckets := make([]string, 0, len(cs.IdleBuckets))
		for name := range cs.IdleBuckets {
			buckets = append(buckets, name)
		}
		sort.Strings(buckets)
		for _, name := range buckets {
			fmt.Fprintf(&b, "capy2api_idle_cache_hit_rate{bucket=\"%s\"} %g\n", promEscapeLabel(name), cs.IdleBuckets[name].CacheHitRate)
		}
	}
	hubs := s.realtimeHubStats()
	onlineHubs := 0
	subs := 0
	for _, h := range hubs {
		if h.Connected {
			onlineHubs++
		}
		subs += h.Subscriptions
	}
	gauge("capy2api_realtime_hubs_connected", "Persistent realtime sockets online.", float64(onlineHubs))
	gauge("capy2api_realtime_subscriptions", "Active realtime jam subscriptions.", float64(subs))
	counter("capy2api_realtime_slow_subscriber_drops_total", "Slow realtime subscribers dropped instead of blocking the hub.", s.realtimeSlowDrops.Load())
	counter("capy2api_realtime_resubscribes_total", "Realtime subscription retries after subscription loss.", s.realtimeResubscribes.Load())
	counter("capy2api_realtime_subscribe_retries_total", "Realtime subscribe frames retried before acknowledgement.", s.realtimeSubscribeRetries.Load())
	counter("capy2api_realtime_subscribe_timeouts_total", "Realtime subscribe waits ended before acknowledgement.", s.realtimeSubscribeTimeouts.Load())
	counter("capy2api_realtime_unsubscribes_total", "Delayed upstream realtime unsubscribes attempted.", s.realtimeUnsubscribes.Load())
	counter("capy2api_realtime_unsubscribe_errors_total", "Delayed upstream realtime unsubscribes that failed to write.", s.realtimeUnsubscribeErrors.Load())
	counter("capy2api_realtime_subscription_limit_rejects_total", "Realtime subscribe requests rejected by the local subscription table limit.", s.realtimeLimitRejects.Load())
	counter("capy2api_stream_divergences_total", "Stream prefix divergences between realtime and public SSE.", s.streamDivergences.Load())
	counter("capy2api_stream_single_block_turns_total", "Streaming turns whose visible content arrived as one block.", s.streamSingleBlocks.Load())
	counter("capy2api_stream_burst_turns_total", "Streaming turns whose visible content arrived as one short burst.", s.streamBurstTurns.Load())
	counter("capy2api_invalid_tool_calls_total", "Tool calls rejected as malformed upstream envelopes.", s.invalidToolCalls.Load())
	gauge("capy2api_prewarm_jams_ready", "Prewarmed blank jams ready to consume.", float64(s.prewarmReadyCount()))

	if s.tunnels != nil {
		ts := s.tunnels.Stats()
		gauge("capy2api_tunnel_online", "Device tunnels currently online.", float64(ts.Online))
		counter("capy2api_tunnel_reconnects_total", "Device tunnel reconnects.", ts.Reconnects)
	}

	sort.Slice(snap, func(i, j int) bool { return snap[i].UID < snap[j].UID })
	if len(snap) > 0 {
		accountLabel := func(uid string) string { return promEscapeLabel(metricsAccountLabel(uid)) }
		familyGauge("capy2api_account_in_flight", "In-flight requests per account.")
		for _, a := range snap {
			fmt.Fprintf(&b, "capy2api_account_in_flight{uid=\"%s\"} %d\n", accountLabel(a.UID), a.InFlight)
		}
		familyGauge("capy2api_account_fails", "Consecutive failures per account.")
		for _, a := range snap {
			fmt.Fprintf(&b, "capy2api_account_fails{uid=\"%s\"} %d\n", accountLabel(a.UID), a.Fails)
		}
		familyGauge("capy2api_account_healthy", "Whether the account can serve right now.")
		for _, a := range snap {
			fmt.Fprintf(&b, "capy2api_account_healthy{uid=\"%s\"} %d\n", accountLabel(a.UID), boolInt(a.Healthy))
		}
		familyGauge("capy2api_account_p50_ms", "Account recent request duration p50.")
		for _, a := range snap {
			fmt.Fprintf(&b, "capy2api_account_p50_ms{uid=\"%s\"} %g\n", accountLabel(a.UID), a.P50Ms)
		}
		familyGauge("capy2api_account_p95_ms", "Account recent request duration p95.")
		for _, a := range snap {
			fmt.Fprintf(&b, "capy2api_account_p95_ms{uid=\"%s\"} %g\n", accountLabel(a.UID), a.P95Ms)
		}
		familyGauge("capy2api_account_ttft_p50_ms", "Account recent time to first token p50.")
		for _, a := range snap {
			fmt.Fprintf(&b, "capy2api_account_ttft_p50_ms{uid=\"%s\"} %g\n", accountLabel(a.UID), a.TTFTP50Ms)
		}
		familyGauge("capy2api_account_ttft_p95_ms", "Account recent time to first token p95.")
		for _, a := range snap {
			fmt.Fprintf(&b, "capy2api_account_ttft_p95_ms{uid=\"%s\"} %g\n", accountLabel(a.UID), a.TTFTP95Ms)
		}
		familyGauge("capy2api_account_success_rate", "Account recent success rate.")
		for _, a := range snap {
			fmt.Fprintf(&b, "capy2api_account_success_rate{uid=\"%s\"} %g\n", accountLabel(a.UID), a.SuccessRate)
		}
		familyCounter("capy2api_account_requests_total", "Requests served by each account.")
		for _, a := range snap {
			fmt.Fprintf(&b, "capy2api_account_requests_total{uid=\"%s\"} %d\n", accountLabel(a.UID), a.Requests)
		}
	}

	keys := s.keys.stats()
	sort.Slice(keys, func(i, j int) bool { return keys[i].Name < keys[j].Name })
	if len(keys) > 0 {
		familyCounter("capy2api_key_requests_total", "Authenticated requests accepted per API key name.")
		for _, k := range keys {
			fmt.Fprintf(&b, "capy2api_key_requests_total{name=\"%s\"} %d\n", promEscapeLabel(k.Name), k.Accepted)
		}
		familyCounter("capy2api_key_rejected_total", "Rejected requests per API key name.")
		for _, k := range keys {
			fmt.Fprintf(&b, "capy2api_key_rejected_total{name=\"%s\"} %d\n", promEscapeLabel(k.Name), k.Rejected)
		}
		familyGauge("capy2api_key_in_flight", "In-flight requests per API key name.")
		for _, k := range keys {
			fmt.Fprintf(&b, "capy2api_key_in_flight{name=\"%s\"} %d\n", promEscapeLabel(k.Name), k.InFlight)
		}
	}

	var rs reqlog.Snapshot
	var lt reqlog.LifetimeStats
	hasRS := s.reqLog != nil
	if hasRS {
		rs = s.reqLog.Snapshot()
		lt = s.reqLog.Lifetime()
		keyNames := make([]string, 0, len(lt.ByKey))
		for name := range lt.ByKey {
			keyNames = append(keyNames, name)
		}
		sort.Strings(keyNames)
		if len(keyNames) > 0 {
			familyCounter("capy2api_key_completed_total", "Completed requests per API key name (process lifetime).")
			for _, name := range keyNames {
				fmt.Fprintf(&b, "capy2api_key_completed_total{name=\"%s\"} %d\n", promEscapeLabel(name), lt.ByKey[name].Requests)
			}
		}
		if len(rs.ByKey) > 0 {
			names := make([]string, 0, len(rs.ByKey))
			for name := range rs.ByKey {
				names = append(names, name)
			}
			sort.Strings(names)
			familyGauge("capy2api_key_success_rate", "Completed request success rate per API key name (recent window).")
			for _, name := range names {
				fmt.Fprintf(&b, "capy2api_key_success_rate{name=\"%s\"} %g\n", promEscapeLabel(name), rs.ByKey[name].SuccessRate)
			}
			familyGauge("capy2api_key_avg_duration_ms", "Average duration per API key name (recent window).")
			for _, name := range names {
				fmt.Fprintf(&b, "capy2api_key_avg_duration_ms{name=\"%s\"} %g\n", promEscapeLabel(name), rs.ByKey[name].AvgDurationMs)
			}
		}
		counter("capy2api_requests_completed_total", "Completed chat requests (process lifetime).", lt.Completed)
		counter("capy2api_requests_succeeded_total", "Successful chat requests (process lifetime).", lt.Succeeded)
		counter("capy2api_requests_failed_total", "Failed chat requests (process lifetime).", lt.Failed)
		gauge("capy2api_in_flight_requests", "Chat requests in flight.", float64(rs.InFlight))
		gauge("capy2api_requests_window_samples", "Requests currently held in the recent statistical window.", float64(len(rs.Recent)))
		gauge("capy2api_request_duration_p50_ms", "Request duration p50 (recent window).", rs.DurationP50Ms)
		gauge("capy2api_request_duration_p95_ms", "Request duration p95 (recent window).", rs.DurationP95Ms)
		gauge("capy2api_ttfb_p50_ms", "Time to first byte p50 (recent window).", rs.TTFP50Ms)
		gauge("capy2api_ttfb_p95_ms", "Time to first byte p95 (recent window).", rs.TTFP95Ms)
		gauge("capy2api_ttft_p50_ms", "Time to first model output token p50 (recent window).", rs.TTFTP50Ms)
		gauge("capy2api_ttft_p95_ms", "Time to first model output token p95 (recent window).", rs.TTFTP95Ms)
		gauge("capy2api_request_cache_hit_rate", "Recent requests cache hit rate.", rs.CacheHitRate)
		gauge("capy2api_request_context_used_avg", "Recent requests average context tokens.", rs.ContextUsedAvg)
		modelSet := make(map[string]struct{}, len(rs.ByModel)+len(lt.ByModel))
		for model := range rs.ByModel {
			modelSet[model] = struct{}{}
		}
		for model := range lt.ByModel {
			modelSet[model] = struct{}{}
		}
		if len(modelSet) > 0 {
			models := make([]string, 0, len(modelSet))
			for model := range modelSet {
				models = append(models, model)
			}
			sort.Strings(models)
			familyCounter("capy2api_model_requests_total", "Requests per served model (process lifetime).")
			for _, model := range models {
				fmt.Fprintf(&b, "capy2api_model_requests_total{model=\"%s\"} %d\n", promEscapeLabel(model), lt.ByModel[model].Requests)
			}
			familyGauge("capy2api_model_requests_window", "Requests per served model in the recent statistical window.")
			for _, model := range models {
				fmt.Fprintf(&b, "capy2api_model_requests_window{model=\"%s\"} %d\n", promEscapeLabel(model), rs.ByModel[model].Requests)
			}
			familyGauge("capy2api_model_ttft_p50_ms", "Time to first model output token p50 by model (recent window).")
			for _, model := range models {
				fmt.Fprintf(&b, "capy2api_model_ttft_p50_ms{model=\"%s\"} %g\n", promEscapeLabel(model), rs.ByModel[model].TTFTP50Ms)
			}
			familyGauge("capy2api_model_ttft_p95_ms", "Time to first model output token p95 by model (recent window).")
			for _, model := range models {
				fmt.Fprintf(&b, "capy2api_model_ttft_p95_ms{model=\"%s\"} %g\n", promEscapeLabel(model), rs.ByModel[model].TTFTP95Ms)
			}
			familyGauge("capy2api_model_cache_hit_rate", "Prompt cache hit rate by model (recent window).")
			for _, model := range models {
				fmt.Fprintf(&b, "capy2api_model_cache_hit_rate{model=\"%s\"} %g\n", promEscapeLabel(model), rs.ByModel[model].CacheHitRate)
			}
			familyCounter("capy2api_model_cache_input_tokens_total", "Observed input tokens by model (process lifetime).")
			for _, model := range models {
				fmt.Fprintf(&b, "capy2api_model_cache_input_tokens_total{model=\"%s\"} %d\n", promEscapeLabel(model), lt.ByModel[model].CacheInputTokens)
			}
			familyCounter("capy2api_model_cache_read_tokens_total", "Observed cache-read tokens by model (process lifetime).")
			for _, model := range models {
				fmt.Fprintf(&b, "capy2api_model_cache_read_tokens_total{model=\"%s\"} %d\n", promEscapeLabel(model), lt.ByModel[model].CacheReadTokens)
			}
			familyCounter("capy2api_model_stream_turns_total", "Streaming turns by model (process lifetime).")
			for _, model := range models {
				fmt.Fprintf(&b, "capy2api_model_stream_turns_total{model=\"%s\"} %d\n", promEscapeLabel(model), lt.ByModel[model].StreamTurns)
			}
			familyCounter("capy2api_model_stream_content_chunks_total", "Visible content chunks delivered by model (process lifetime).")
			for _, model := range models {
				fmt.Fprintf(&b, "capy2api_model_stream_content_chunks_total{model=\"%s\"} %d\n", promEscapeLabel(model), lt.ByModel[model].ContentChunksTotal)
			}
			familyCounter("capy2api_model_stream_one_block_turns_total", "Streaming turns whose content arrived as one block, by model (process lifetime).")
			for _, model := range models {
				fmt.Fprintf(&b, "capy2api_model_stream_one_block_turns_total{model=\"%s\"} %d\n", promEscapeLabel(model), lt.ByModel[model].OneBlockTurns)
			}
			familyCounter("capy2api_model_stream_burst_turns_total", "Streaming turns whose content arrived as one short burst, by model (process lifetime).")
			for _, model := range models {
				fmt.Fprintf(&b, "capy2api_model_stream_burst_turns_total{model=\"%s\"} %d\n", promEscapeLabel(model), lt.ByModel[model].BurstTurns)
			}
			familyCounter("capy2api_model_stream_reconnects_total", "Public SSE reconnects by model (process lifetime).")
			for _, model := range models {
				fmt.Fprintf(&b, "capy2api_model_stream_reconnects_total{model=\"%s\"} %d\n", promEscapeLabel(model), lt.ByModel[model].ReconnectsTotal)
			}
			familyCounter("capy2api_model_stream_divergences_total", "Stream prefix divergences by model (process lifetime).")
			for _, model := range models {
				fmt.Fprintf(&b, "capy2api_model_stream_divergences_total{model=\"%s\"} %d\n", promEscapeLabel(model), lt.ByModel[model].DivergencesTotal)
			}
		}
	}
	return b.String()
}

// promEscapeLabel escapes a label value per the Prometheus exposition format:
// only backslash, double quote, and newline have escapes; other control
// characters are replaced with spaces so the line remains parseable.
func promEscapeLabel(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\r', '\t':
			b.WriteByte(' ')
		default:
			if r < 0x20 || r == 0x7f {
				b.WriteByte(' ')
			} else {
				b.WriteRune(r)
			}
		}
	}
	return b.String()
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
