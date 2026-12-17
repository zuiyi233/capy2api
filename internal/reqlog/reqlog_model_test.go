package reqlog

import (
	"math"
	"testing"
)

func TestSnapshotByModelTTFT(t *testing.T) {
	r := New(Config{})
	r.Begin()
	r.Record(Event{RequestID: "req-1", Model: "m1", OK: true, DurationMs: 100, TTFTMs: 100})
	r.Begin()
	r.Record(Event{RequestID: "req-2", Model: "m1", OK: true, DurationMs: 200, TTFTMs: 300})
	r.Begin()
	r.Record(Event{RequestID: "req-3", Model: "m1", OK: false, DurationMs: 50})
	r.Begin()
	r.Record(Event{RequestID: "req-4", Model: "m2", OK: true, DurationMs: 80, TTFTMs: 40})

	snap := r.Snapshot()
	m1 := snap.ByModel["m1"]
	if m1.Requests != 3 || m1.Succeeded != 2 || m1.Failed != 1 {
		t.Fatalf("m1 counts = %+v", m1)
	}
	if m1.TTFTSamples != 2 || m1.TTFTP50Ms != 100 || m1.TTFTP95Ms != 300 {
		t.Fatalf("m1 ttft = %+v", m1)
	}
	if math.Abs(m1.SuccessRate-2.0/3.0) > 1e-9 || math.Abs(m1.AvgDurationMs-350.0/3.0) > 1e-9 {
		t.Fatalf("m1 rates = %+v", m1)
	}
	m2 := snap.ByModel["m2"]
	if m2.Requests != 1 || m2.TTFTP50Ms != 40 || m2.TTFTP95Ms != 40 {
		t.Fatalf("m2 = %+v", m2)
	}
}
