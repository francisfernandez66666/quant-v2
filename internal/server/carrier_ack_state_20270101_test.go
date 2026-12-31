// carrier_ack_state_20270101_test.go — WQ5 / §494 manifest 与本地 ACK 状态冲突显式暴露。
package server

import "testing"

// TestCarrierManifestPayloadAckState 锁三态：pending / aligned / mismatch。
func TestCarrierManifestPayloadAckState(t *testing.T) {
	doc := &carrierManifest{StrategyVersion: "v100", RequestState: carrierStateAcked}
	if got := carrierManifestPayload(doc, "")["ack_state"]; got != "pending" {
		t.Fatalf("无 ACK 应为 pending，实得 %v", got)
	}
	doc.LastAck = &carrierAck{StrategyVersion: "v100", OK: true}
	if got := carrierManifestPayload(doc, "")["ack_state"]; got != "aligned" {
		t.Fatalf("版本一致且 ok=true 应为 aligned，实得 %v", got)
	}
	doc.LastAck = &carrierAck{StrategyVersion: "v99", OK: true}
	if got := carrierManifestPayload(doc, "")["ack_state"]; got != "mismatch" {
		t.Fatalf("版本漂移应显式 mismatch，实得 %v", got)
	}
	doc.LastAck = &carrierAck{StrategyVersion: "v100", OK: false, Reason: "updater_abort"}
	if got := carrierManifestPayload(doc, "")["ack_state"]; got != "mismatch" {
		t.Fatalf("ACK ok=false 不得报静默成功，实得 %v", got)
	}
}
