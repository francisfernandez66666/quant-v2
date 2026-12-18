package trading

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"quant-trading-v2/internal/config"
)

func healthServer(t *testing.T, body map[string]interface{}) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	}))
}

// 中文：/health 的 strategy_connected 三态与防幽灵单读数断言。
func TestHealthStrategyConnectedTrue(t *testing.T) {
	srv := healthServer(t, map[string]interface{}{
		"ok": true, "broker_connected": false, "queued_connected": false,
		"strategy_connected": true,
	})
	defer srv.Close()
	c := NewQMTClient(srv.URL, "tk", time.Second, 0)
	ok, err := c.Health()
	if err != nil || !ok {
		t.Fatalf("Health=%v err=%v, want true", ok, err)
	}
	if v, known := c.StrategySelfLoop(); !v || !known {
		t.Fatalf("StrategySelfLoop=%v,%v want true,true", v, known)
	}
	if _, known := c.QueuedConnected(); known {
		t.Fatalf("queued must become unknown once strategy self-loop is true")
	}
}

func TestHealthStrategyConnectedFalseKeepsOldTier(t *testing.T) {
	srv := healthServer(t, map[string]interface{}{
		"ok": true, "broker_connected": false, "strategy_connected": false,
	})
	defer srv.Close()
	c := NewQMTClient(srv.URL, "tk", time.Second, 0)
	ok, err := c.Health()
	if err != nil || ok {
		t.Fatalf("Health=%v err=%v, want false", ok, err)
	}
}

func TestHealthOldGatewayWithoutStrategyKeyUnchanged(t *testing.T) {
	srv := healthServer(t, map[string]interface{}{
		"ok": true, "broker_connected": true,
	})
	defer srv.Close()
	c := NewQMTClient(srv.URL, "tk", time.Second, 0)
	ok, err := c.Health()
	if err != nil || !ok {
		t.Fatalf("Health=%v err=%v, want true (old gateway)", ok, err)
	}
	if _, known := c.StrategySelfLoop(); known {
		t.Fatalf("old gateway must report strategy self-loop unknown")
	}
}

type selfLoopExec struct {
	NoopExecutor
	v     bool
	known bool
}

func (e selfLoopExec) StrategySelfLoop() (bool, bool) { return e.v, e.known }

func TestControllerStrategySelfLoop(t *testing.T) {
	db := ebDB(t)
	ctrl := NewController(selfLoopExec{v: true, known: true}, db, "u_1",
		config.QMTConfig{}, nil)
	if !ctrl.StrategySelfLoop() {
		t.Fatalf("controller must forward strategy self-loop true")
	}
	ctrl2 := NewController(selfLoopExec{v: false, known: false}, db, "u_1",
		config.QMTConfig{}, nil)
	if ctrl2.StrategySelfLoop() {
		t.Fatalf("unknown must not be read as self-loop")
	}
}
