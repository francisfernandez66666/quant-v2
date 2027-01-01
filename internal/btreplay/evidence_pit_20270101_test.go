// WQ4 / §493：PIT 降级必须写入候选证据包，auto-adjudicate 才能拒绝自动晋级。
package btreplay

import (
	"strings"
	"testing"
)

func TestEvidenceCarriesPITDegraded(t *testing.T) {
	degraded := &summary{Count: 3, PITDegraded: true}
	ev := evidenceFromSummary(degraded)
	if !ev.PITDegraded {
		t.Fatal("PITDegraded summary 未写入 replayEvidence")
	}
	line := marshalEvidenceLine(ev)
	if !strings.Contains(line, `"pit_degraded":true`) {
		t.Fatalf("EVIDENCE_JSON 缺 pit_degraded=true: %s", line)
	}
	ok := evidenceFromSummary(&summary{Count: 3, PITDegraded: false})
	if ok.PITDegraded || strings.Contains(marshalEvidenceLine(ok), `"pit_degraded"`) {
		t.Fatal("非降级证据不应带 pit_degraded")
	}
}
