package main

import (
	"flag"
	"reflect"
	"testing"
)

// §RESEARCH-ZERO-OUTPUT A：bool 必须单 token（--key=true|false），否则会吞掉后续 flag。
func TestPayloadArgsBoolDoesNotSwallowFollowingFlags(t *testing.T) {
	payload := map[string]any{
		"start": "20260101", "end": "20261218", "h": float64(5),
		"min-stocks": float64(10), "max-factors": float64(8), "split": 0.7,
		"min-ir": 0.3, "min-days": float64(20), "min-gen-t": -2.0,
		"metric": "ir", "factors": "Mom20,BP", "codes": "a.csv",
		"pool": "all", "top-n": float64(2), "dedup-jaccard": 0.8,
		"guard-strong": 0.45, "guard-weak": 0.2, "min-yr-sign": float64(0),
		"change-gate": false, "staleness-days": float64(30),
		"hysteresis": 0.05, "availability-policy": "strict",
		"wf-policy": "rolling", "train-days": float64(252),
		"test-days": float64(63), "step-days": float64(63),
		"purge-days": float64(5), "embargo-days": float64(0),
		"sampler": "grid", "sampler-seed": float64(20261207),
		"protect-new": float64(0), "fsa-max-freq": 0.15,
		"dedup-crossbatch-exact": true, "vag-llm": false,
	}
	keys := []string{
		"start", "end", "h", "min-stocks", "max-factors", "split",
		"min-ir", "min-days", "min-gen-t", "metric", "factors", "codes",
		"pool", "top-n", "dedup-jaccard", "guard-strong", "guard-weak",
		"min-yr-sign", "change-gate", "staleness-days", "hysteresis",
		"availability-policy", "wf-policy", "train-days", "test-days",
		"step-days", "purge-days", "embargo-days", "sampler", "sampler-seed",
		"protect-new", "fsa-max-freq", "dedup-crossbatch-exact", "vag-llm",
	}
	args := payloadArgs(payload, keys...)
	fs := flag.NewFlagSet("discover-factors", flag.ContinueOnError)
	sStart := fs.String("start", "", "")
	sEnd := fs.String("end", "", "")
	fh := fs.Int("h", 0, "")
	fMinStocks := fs.Int("min-stocks", 0, "")
	fMaxFactors := fs.Int("max-factors", 0, "")
	fSplit := fs.Float64("split", 0, "")
	fMinIR := fs.Float64("min-ir", 0, "")
	fMinDays := fs.Int("min-days", 0, "")
	fMinGenT := fs.Float64("min-gen-t", 0, "")
	fMetric := fs.String("metric", "", "")
	fFactors := fs.String("factors", "", "")
	fCodes := fs.String("codes", "", "")
	fPool := fs.String("pool", "", "")
	fTopN := fs.Int("top-n", 0, "")
	fDedup := fs.Float64("dedup-jaccard", 0, "")
	fGuardStrong := fs.Float64("guard-strong", 0, "")
	fGuardWeak := fs.Float64("guard-weak", 0, "")
	fMinYr := fs.Int("min-yr-sign", 0, "")
	fChangeGate := fs.Bool("change-gate", true, "")
	fStale := fs.Int("staleness-days", 0, "")
	fHyst := fs.Float64("hysteresis", 0, "")
	fAvail := fs.String("availability-policy", "", "")
	fWF := fs.String("wf-policy", "", "")
	fTrain := fs.Int("train-days", 0, "")
	fTest := fs.Int("test-days", 0, "")
	fStep := fs.Int("step-days", 0, "")
	fPurge := fs.Int("purge-days", 0, "")
	fEmbargo := fs.Int("embargo-days", 0, "")
	fSampler := fs.String("sampler", "", "")
	fSeed := fs.Int64("sampler-seed", 0, "")
	fProtect := fs.Int("protect-new", 0, "")
	fFSA := fs.Float64("fsa-max-freq", 0, "")
	fCross := fs.Bool("dedup-crossbatch-exact", true, "")
	fVag := fs.Bool("vag-llm", true, "")
	if err := fs.Parse(args); err != nil {
		t.Fatalf("flag parse failed: %v args=%v", err, args)
	}
	if *sStart != "20260101" || *sEnd != "20261218" || *fh != 5 || *fMinStocks != 10 {
		t.Fatalf("basic flags lost: start=%s end=%s h=%d minStocks=%d", *sStart, *sEnd, *fh, *fMinStocks)
	}
	if *fMaxFactors != 8 || *fSplit != 0.7 || *fMinIR != 0.3 || *fMinDays != 20 || *fMinGenT != -2.0 {
		t.Fatalf("guard/split flags lost: max=%d split=%v minIR=%v minDays=%d minGenT=%v",
			*fMaxFactors, *fSplit, *fMinIR, *fMinDays, *fMinGenT)
	}
	if *fMetric != "ir" || *fFactors != "Mom20,BP" || *fCodes != "a.csv" || *fPool != "all" || *fTopN != 2 {
		t.Fatalf("string/top-n flags lost: metric=%s factors=%s codes=%s pool=%s topN=%d",
			*fMetric, *fFactors, *fCodes, *fPool, *fTopN)
	}
	if *fDedup != 0.8 || *fGuardStrong != 0.45 || *fGuardWeak != 0.2 || *fMinYr != 0 {
		t.Fatalf("dedup/guard flags lost")
	}
	if *fChangeGate != false || *fStale != 30 || *fHyst != 0.05 {
		t.Fatalf("change-gate/cooldown lost: gate=%v stale=%d hyst=%v", *fChangeGate, *fStale, *fHyst)
	}
	if *fAvail != "strict" || *fWF != "rolling" || *fTrain != 252 || *fTest != 63 || *fStep != 63 || *fPurge != 5 || *fEmbargo != 0 {
		t.Fatalf("wf/availability flags lost")
	}
	if *fSampler != "grid" || *fSeed != 20261207 || *fProtect != 0 || *fFSA != 0.15 || *fCross != true || *fVag != false {
		t.Fatalf("sampler/protect/fsa flags lost: sampler=%s seed=%d protect=%d fsa=%v cross=%v vag=%v",
			*fSampler, *fSeed, *fProtect, *fFSA, *fCross, *fVag)
	}
	_ = reflect.DeepEqual(args, args)
}
