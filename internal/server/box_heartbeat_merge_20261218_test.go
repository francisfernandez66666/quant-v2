package server

import (
	"testing"
	"time"
)

// §FACAI-BOX-SIGNALS（2026-12-18）：素心跳不得覆盖富心跳字段。
func TestBoxHeartbeatRichFieldsSurviveBareHeartbeat(t *testing.T) {
	s := heartbeatTestServer(t)
	t1 := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	age := int64(12)
	logAt := t1.Add(-12 * time.Second).Format(time.RFC3339)
	s.recordBoxHeartbeat("u_1", qmtReportEvent{
		Type: "heartbeat", At: "2026-12-18T18:00:00+08:00",
		ClientProc: "running", StrategyVersion: "v900-20261218",
		StrategyLogAt: logAt, StrategyLogAgeSec: &age,
	}, t1)
	t2 := t1.Add(time.Minute)
	s.recordBoxHeartbeat("u_1", qmtReportEvent{
		Type: "heartbeat", At: "2026-12-18T18:01:00+08:00",
		ClientProc: "unknown",
	}, t2)
	out := s.boxHeartbeatReadout("u_1", t2)
	if out.ClientProc != "running" || out.StrategyVersion != "v900-20261218" ||
		out.StrategyLogAt == "" || out.StrategyLogAgeSec == nil || *out.StrategyLogAgeSec != 72 {
		t.Fatalf("bare heartbeat wiped rich fields: %+v", out)
	}
	if out.BoxAt != "2026-12-18T18:01:00+08:00" {
		t.Fatalf("at must refresh: %+v", out)
	}
}

func TestBoxHeartbeatKnownProcStillOverwrites(t *testing.T) {
	s := heartbeatTestServer(t)
	t1 := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	s.recordBoxHeartbeat("u_1", qmtReportEvent{Type: "heartbeat", ClientProc: "running"}, t1)
	s.recordBoxHeartbeat("u_1", qmtReportEvent{Type: "heartbeat", ClientProc: "stopped"}, t1.Add(time.Minute))
	out := s.boxHeartbeatReadout("u_1", t1)
	if out.ClientProc != "stopped" {
		t.Fatalf("known proc must overwrite: %+v", out)
	}
}
