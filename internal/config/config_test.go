package config

import (
	"encoding/json"
	"testing"
	"time"
)

func TestMaxBodyDefaultsAndEnv(t *testing.T) {
	c := Defaults()
	if c.Server.MaxBodyMB != 32 {
		t.Fatalf("default max_body_mb = %d, want 32", c.Server.MaxBodyMB)
	}
	t.Setenv("CAPY2API_MAX_BODY_MB", "64")
	c.applyEnv()
	if c.Server.MaxBodyMB != 64 {
		t.Fatalf("env max_body_mb = %d, want 64", c.Server.MaxBodyMB)
	}
	t.Setenv("CAPY2API_MAX_BODY_MB", "invalid")
	c.applyEnv()
	if c.Server.MaxBodyMB != 64 {
		t.Fatalf("invalid env changed max_body_mb = %d, want 64", c.Server.MaxBodyMB)
	}
}

func TestStreamHeartbeatAndReasoningDefaultsAndEnv(t *testing.T) {
	c := Defaults()
	if c.Server.HeartbeatInterval.Std() != 10*time.Second {
		t.Fatalf("default heartbeat_interval = %s, want 10s", c.Server.HeartbeatInterval.Std())
	}
	if !c.Server.ReasoningAsContent {
		t.Fatal("default reasoning_as_content = false, want true")
	}
	t.Setenv("CAPY2API_HEARTBEAT_INTERVAL", "3s")
	t.Setenv("CAPY2API_REASONING_AS_CONTENT", "0")
	c.applyEnv()
	if c.Server.HeartbeatInterval.Std() != 3*time.Second {
		t.Fatalf("env heartbeat_interval = %s, want 3s", c.Server.HeartbeatInterval.Std())
	}
	if c.Server.ReasoningAsContent {
		t.Fatal("env reasoning_as_content=0 did not disable fallback")
	}
	t.Setenv("CAPY2API_HEARTBEAT_INTERVAL", "off")
	t.Setenv("CAPY2API_REASONING_AS_CONTENT", "1")
	c.applyEnv()
	if c.Server.HeartbeatInterval.Std() != 0 {
		t.Fatalf("heartbeat_interval=off gave %s, want 0", c.Server.HeartbeatInterval.Std())
	}
	if !c.Server.ReasoningAsContent {
		t.Fatal("env reasoning_as_content=1 did not enable fallback")
	}
}

func TestRealtimeTerminalOnlyAndSubscribeWaitConfig(t *testing.T) {
	c := Defaults()
	if c.Realtime.SubscribeWait.Std() != 800*time.Millisecond {
		t.Fatalf("default subscribe_wait = %s, want 800ms", c.Realtime.SubscribeWait.Std())
	}
	if c.Realtime.UnsubscribeDelay.Std() != 5*time.Minute {
		t.Fatalf("default unsubscribe_delay = %s, want 5m", c.Realtime.UnsubscribeDelay.Std())
	}
	if c.Realtime.KeepaliveInterval.Std() != 30*time.Second {
		t.Fatalf("default keepalive_interval = %s, want 30s", c.Realtime.KeepaliveInterval.Std())
	}
	if c.DeviceTunnel.VerboseLogs || c.Upstream.ToolsMode != "envelope" {
		t.Fatalf("default verbose_logs=%v tools_mode=%q", c.DeviceTunnel.VerboseLogs, c.Upstream.ToolsMode)
	}
	if len(c.Realtime.TerminalOnlyModels) != 1 || c.Realtime.TerminalOnlyModels[0] != "deepseek/" {
		t.Fatalf("default terminal_only_models = %#v", c.Realtime.TerminalOnlyModels)
	}
	t.Setenv("CAPY2API_REALTIME_SUBSCRIBE_WAIT", "100ms")
	t.Setenv("CAPY2API_REALTIME_TERMINAL_ONLY_MODELS", "zai/, deepseek/")
	c.applyEnv()
	if c.Realtime.SubscribeWait.Std() != 100*time.Millisecond {
		t.Fatalf("env subscribe_wait = %s", c.Realtime.SubscribeWait.Std())
	}
	if len(c.Realtime.TerminalOnlyModels) != 2 || c.Realtime.TerminalOnlyModels[0] != "zai/" || c.Realtime.TerminalOnlyModels[1] != "deepseek/" {
		t.Fatalf("env terminal_only_models = %#v", c.Realtime.TerminalOnlyModels)
	}
	t.Setenv("CAPY2API_REALTIME_TERMINAL_ONLY_MODELS", "none")
	c.applyEnv()
	if len(c.Realtime.TerminalOnlyModels) != 0 {
		t.Fatalf("none should disable terminal_only_models: %#v", c.Realtime.TerminalOnlyModels)
	}
	// Loading an older config without the new field keeps the default, while an
	// explicit empty array disables the suppression.
	c2 := Defaults()
	if err := json.Unmarshal([]byte(`{}`), c2); err != nil || len(c2.Realtime.TerminalOnlyModels) != 1 {
		t.Fatalf("missing field did not keep default: %#v err=%v", c2.Realtime.TerminalOnlyModels, err)
	}
	c3 := Defaults()
	if err := json.Unmarshal([]byte(`{"realtime":{"terminal_only_models":[]}}`), c3); err != nil || len(c3.Realtime.TerminalOnlyModels) != 0 {
		t.Fatalf("explicit [] did not clear defaults: %#v err=%v", c3.Realtime.TerminalOnlyModels, err)
	}
	t.Setenv("CAPY2API_REALTIME_SUBSCRIBE_WAIT", "off")
	c.applyEnv()
	if c.Realtime.SubscribeWait.Std() != 0 {
		t.Fatalf("off subscribe_wait = %s", c.Realtime.SubscribeWait.Std())
	}
}
